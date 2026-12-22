/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/akhenakh/sgp4"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	ntnv1alpha1 "github.com/thc1006/ntn-operators/api/v1alpha1"
	"github.com/thc1006/ntn-operators/pkg/ephemeris"
	"github.com/thc1006/ntn-operators/pkg/netutil"
)

func ephWithSource(srcType, url string) *ntnv1alpha1.SatelliteEphemeris {
	return &ntnv1alpha1.SatelliteEphemeris{
		Spec: ntnv1alpha1.SatelliteEphemerisSpec{
			Source: ntnv1alpha1.EphemerisSource{Type: srcType, URL: url},
		},
	}
}

func TestSourceHostRefusal(t *testing.T) {
	const celestrak = "https://celestrak.org/NORAD/elements/gp.php?GROUP=oneweb&FORMAT=json"
	cases := []struct {
		name, srcType, url, allow string
		refused                   bool
	}{
		{"CelesTrak host off the list", "CelesTrak", celestrak, "space-track.org", true},
		{"CelesTrak host on the list", "CelesTrak", celestrak, "celestrak.org", false},
		// Check would refuse the userinfo, but an empty list must change nothing.
		{"empty list", "CelesTrak", "https://user:pw@mirror.example/gp", "", false},
		{"SpaceTrack is not gated", "SpaceTrack", "https://www.space-track.org/basicspacedata/query/x", "celestrak.org", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := &SatelliteEphemerisReconciler{SourceHostAllowlist: netutil.ParseEndpointAllowlist(tc.allow)}
			err := r.sourceHostRefusal(ephWithSource(tc.srcType, tc.url))
			if got := errors.Is(err, netutil.ErrEndpointNotAllowed); got != tc.refused || (err != nil) != tc.refused {
				t.Fatalf("sourceHostRefusal = %v, want refused=%v", err, tc.refused)
			}
		})
	}
}

// TestSourceHostAllowlist_RefusalServesNoCache: a cache inside its refresh window came from
// the refused host, so it must not be served and the pass windows it backed must go.
func TestSourceHostAllowlist_RefusalServesNoCache(t *testing.T) {
	sch := makeScheme(t)
	const interval = 4 * time.Hour
	eph := &ntnv1alpha1.SatelliteEphemeris{
		ObjectMeta: metav1.ObjectMeta{Name: "eph-refused", Namespace: "default", UID: "uid-refused", Generation: 1},
		Spec: ntnv1alpha1.SatelliteEphemerisSpec{Source: ntnv1alpha1.EphemerisSource{
			Type: "CelesTrak", URL: "https://elsewhere.example/gp", RefreshInterval: metav1.Duration{Duration: interval},
		}},
		Status: ntnv1alpha1.SatelliteEphemerisStatus{
			NextPassWindows:             []ntnv1alpha1.PassWindow{{Satellite: "ISS", NoradID: 25544}},
			LastPassPredictionInputHash: "h",
		},
	}
	cli := fake.NewClientBuilder().WithScheme(sch).WithObjects(eph).WithStatusSubresource(eph).Build()
	fetcher := &mockGPFetcher{}
	rec := events.NewFakeRecorder(10)
	r := &SatelliteEphemerisReconciler{
		Client: cli, Scheme: sch, Recorder: rec, Fetcher: fetcher,
		SourceHostAllowlist: netutil.ParseEndpointAllowlist("celestrak.org"),
	}
	key := client.ObjectKeyFromObject(eph)
	r.ommCache.Store(key, cachedFetch{
		result:   ephemeris.GPFetchResult{OMMs: []sgp4.OMM{issOMMForTest()}, SatelliteCount: 1, FetchedAt: time.Now().Add(-time.Hour)},
		fetchKey: fetchInputKey(eph.Spec),
		uid:      eph.UID,
	})

	for range 2 {
		res, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: key})
		if err != nil || res.RequeueAfter != interval {
			t.Fatalf("Reconcile = (%+v, %v), want a requeue after %s", res, err, interval)
		}
	}
	got := &ntnv1alpha1.SatelliteEphemeris{}
	if err := cli.Get(context.Background(), key, got); err != nil {
		t.Fatal(err)
	}
	c := meta.FindStatusCondition(got.Status.Conditions, ntnv1alpha1.ConditionGPDataFetched)
	if c == nil || c.Status != metav1.ConditionFalse || c.Reason != reasonSourceHostNotAllowed {
		t.Fatalf("GPDataFetched = %+v, want False/%s", c, reasonSourceHostNotAllowed)
	}
	if len(got.Status.NextPassWindows) != 0 || got.Status.LastPassPredictionInputHash != "" || got.Status.SatelliteCount != 0 {
		t.Errorf("status still carries data from the refused host: %+v", got.Status)
	}
	if fetcher.calls != 0 {
		t.Errorf("the refused source was fetched %d times", fetcher.calls)
	}
	if n := len(rec.Events); n != 1 {
		t.Errorf("got %d events for one refusal episode, want 1", n)
	}
}

// TestSourceHostAllowlist_RedirectOffList builds the GP client as cmd/main.go does. A listed
// host that redirects to an unlisted one must not get the unlisted one contacted, and the
// error, which reaches the CR, must not carry the Location's password or query.
func TestSourceHostAllowlist_RedirectOffList(t *testing.T) {
	var contacted atomic.Bool
	unlisted := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { contacted.Store(true) }))
	defer unlisted.Close()
	_, port, _ := net.SplitHostPort(unlisted.Listener.Addr().String())
	listed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://user:secret@localhost:"+port+"/gp.php?token=abc123", http.StatusFound)
	}))
	defer listed.Close()

	listedHost, _, _ := net.SplitHostPort(listed.Listener.Addr().String())
	allow := netutil.ParseEndpointAllowlist(listedHost)
	gpClient := netutil.NewSafeHTTPClient(5*time.Second,
		netutil.WithPrivateHostAllowlist(netutil.ParseEndpointAllowlist(listedHost+",localhost")),
		netutil.WithRedirectHostAllowlist(allow))
	r := &SatelliteEphemerisReconciler{SourceHostAllowlist: allow}

	eph := ephWithSource("CelesTrak", listed.URL+"/gp.php?GROUP=x&FORMAT=json")
	if err := r.sourceHostRefusal(eph); err != nil {
		t.Fatalf("listed source host refused: %v", err)
	}
	_, fetchErr := ephemeris.NewCelesTrakFetcher(gpClient).Fetch(context.Background(), eph.Spec.Source.URL)
	if contacted.Load() {
		t.Fatal("the unlisted redirect target was contacted")
	}
	reason, requeueAfter, asErr := classifyFetchError(fetchErr, 4*time.Hour)
	if reason != reasonSourceHostNotAllowed || requeueAfter != 4*time.Hour || asErr {
		t.Fatalf("classifyFetchError(%v) = (%s, %s, %v), want (%s, 4h0m0s, false)",
			fetchErr, reason, requeueAfter, asErr, reasonSourceHostNotAllowed)
	}
	if msg := fetchErr.Error(); strings.Contains(msg, "secret") || strings.Contains(msg, "token") {
		t.Errorf("fetch error %q carries the redirect's password or query", msg)
	}
}

// TestSourceHostAllowlist_RedirectRefusalServesCache: the cache is from the listed URL, so the
// failed fetch and its backoff serve it under SourceHostNotAllowed and retry once per interval.
func TestSourceHostAllowlist_RedirectRefusalServesCache(t *testing.T) {
	sch := makeScheme(t)
	const interval = 4 * time.Hour
	eph := &ntnv1alpha1.SatelliteEphemeris{
		ObjectMeta: metav1.ObjectMeta{Name: "eph-redirect", Namespace: "default", UID: "uid-redirect", Generation: 1},
		Spec: ntnv1alpha1.SatelliteEphemerisSpec{Source: ntnv1alpha1.EphemerisSource{
			Type: "CelesTrak", URL: "https://celestrak.org/x", RefreshInterval: metav1.Duration{Duration: interval},
		}},
	}
	key := client.ObjectKeyFromObject(eph)
	r := &SatelliteEphemerisReconciler{
		Client: fake.NewClientBuilder().WithScheme(sch).Build(), Scheme: sch, Recorder: events.NewFakeRecorder(10),
	}
	// Older than the refresh interval, so cacheServe gives no window and a fetch is due.
	r.ommCache.Store(key, cachedFetch{
		result:   ephemeris.GPFetchResult{OMMs: []sgp4.OMM{issOMMForTest()}, FetchedAt: time.Now().Add(-5 * time.Hour)},
		fetchKey: fetchInputKey(eph.Spec),
		uid:      eph.UID,
	})
	refused := fmt.Errorf("executing request: %w",
		fmt.Errorf("%w: redirect to host %q", netutil.ErrEndpointNotAllowed, "elsewhere.example"))
	req := reconcile.Request{NamespacedName: key}

	fetched, res, err := r.obtainOMMs(context.Background(), req, eph, &mockGPFetcher{err: refused},
		interval, time.Now(), &clampWarn{})
	if err != nil || res != nil {
		t.Fatalf("obtainOMMs: err=%v res=%v, want the cache served", err, res)
	}
	replayed, res, err := r.acquireOMMs(context.Background(), req, eph, interval, time.Now(), &clampWarn{})
	if err != nil || res != nil {
		t.Fatalf("acquireOMMs: err=%v res=%v, want the backoff to serve the cache", err, res)
	}
	if c, _ := r.cachedOMMResult(key); time.Until(c.nextFetchAttempt) < interval-time.Minute {
		t.Errorf("next fetch attempt in %s, want about %s", time.Until(c.nextFetchAttempt), interval)
	}
	for name, o := range map[string]ommFetchOutcome{"failed fetch": fetched, "backoff replay": replayed} {
		if !o.servedCacheOnError || o.serveReason != reasonSourceHostNotAllowed {
			t.Errorf("%s: servedCacheOnError=%v serveReason=%q, want true and %q",
				name, o.servedCacheOnError, o.serveReason, reasonSourceHostNotAllowed)
		}
	}
}

// TestApplyFetchBackoff_RedirectRefusalsThenTransient: refusals are their own class, so a run of
// them must not push the first transient failure past the 1-minute ramp base (#236).
func TestApplyFetchBackoff_RedirectRefusalsThenTransient(t *testing.T) {
	base := time.Unix(1_700_000_000, 0).UTC()
	c := &cachedFetch{}
	for range 4 {
		applyFetchBackoff(c, netutil.ErrEndpointNotAllowed, "k", 4*time.Hour, base)
	}
	applyFetchBackoff(c, errors.New("dial tcp: i/o timeout"), "k", 4*time.Hour, base)
	if got := c.nextFetchAttempt.Sub(base); got != time.Minute {
		t.Fatalf("transient backoff after refusals = %s, want 1m", got)
	}
}
