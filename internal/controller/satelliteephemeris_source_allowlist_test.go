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
	"sync/atomic"
	"testing"
	"time"

	"github.com/akhenakh/sgp4"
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

func TestFetcherForSource_SourceHostAllowlist(t *testing.T) {
	const celestrak = "https://celestrak.org/NORAD/elements/gp.php?GROUP=oneweb&FORMAT=json"

	t.Run("CelesTrak host not in allow-list is refused before any dial", func(t *testing.T) {
		r := &SatelliteEphemerisReconciler{
			Fetcher:             &mockGPFetcher{}, // present, but must not be returned
			SourceHostAllowlist: netutil.ParseEndpointAllowlist("space-track.org"),
		}
		f, err := r.fetcherForSource(context.Background(), ephWithSource("CelesTrak", celestrak))
		if !errors.Is(err, errSourceHostNotAllowed) {
			t.Fatalf("expected errSourceHostNotAllowed, got %v", err)
		}
		if f != nil {
			t.Errorf("no fetcher must be returned on a policy refusal, got %T", f)
		}
	})

	t.Run("CelesTrak host in allow-list is permitted", func(t *testing.T) {
		r := &SatelliteEphemerisReconciler{
			Fetcher:             &mockGPFetcher{},
			SourceHostAllowlist: netutil.ParseEndpointAllowlist("celestrak.org"),
		}
		f, err := r.fetcherForSource(context.Background(), ephWithSource("CelesTrak", celestrak))
		if err != nil {
			t.Fatalf("allow-listed host must be permitted, got %v", err)
		}
		if f == nil {
			t.Error("expected the configured fetcher, got nil")
		}
	})

	t.Run("empty allow-list permits any host (backward compatible)", func(t *testing.T) {
		r := &SatelliteEphemerisReconciler{Fetcher: &mockGPFetcher{}} // zero-value allow-list
		if _, err := r.fetcherForSource(context.Background(), ephWithSource("CelesTrak", celestrak)); err != nil {
			t.Fatalf("empty allow-list must permit any host, got %v", err)
		}
	})

	t.Run("SpaceTrack is not gated by the source-host allow-list", func(t *testing.T) {
		// SpaceTrack's contact host is the admin-hardcoded API base, so the CelesTrak-scoped
		// gate must not fire even when the source URL host is absent from the allow-list.
		r := &SatelliteEphemerisReconciler{
			SpaceTrackFetcher:   nil, // disabled → a DIFFERENT error, never the host refusal
			SourceHostAllowlist: netutil.ParseEndpointAllowlist("celestrak.org"),
		}
		_, err := r.fetcherForSource(context.Background(),
			ephWithSource("SpaceTrack", "https://www.space-track.org/basicspacedata/query/..."))
		if errors.Is(err, errSourceHostNotAllowed) {
			t.Fatalf("SpaceTrack must not be gated by the source-host allow-list, got %v", err)
		}
	})
}

// TestSourceHostAllowlist_RedirectOffList builds the GP client as cmd/main.go does. A listed
// host that redirects to an unlisted one must not get the unlisted one contacted.
func TestSourceHostAllowlist_RedirectOffList(t *testing.T) {
	var contacted atomic.Bool
	unlisted := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { contacted.Store(true) }))
	defer unlisted.Close()
	_, port, _ := net.SplitHostPort(unlisted.Listener.Addr().String())
	listed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://localhost:"+port+"/gp.php", http.StatusFound)
	}))
	defer listed.Close()

	allow := netutil.ParseEndpointAllowlist("127.0.0.1")
	gpClient := netutil.NewSafeHTTPClient(5*time.Second,
		netutil.WithPrivateHostAllowlist(netutil.ParseEndpointAllowlist("127.0.0.1,localhost")),
		netutil.WithRedirectHostAllowlist(allow))
	r := &SatelliteEphemerisReconciler{Fetcher: ephemeris.NewCelesTrakFetcher(gpClient), SourceHostAllowlist: allow}

	eph := ephWithSource("CelesTrak", listed.URL+"/gp.php?GROUP=x&FORMAT=json")
	f, err := r.fetcherForSource(context.Background(), eph)
	if err != nil {
		t.Fatalf("listed source host refused: %v", err)
	}
	_, fetchErr := f.Fetch(context.Background(), eph.Spec.Source.URL)
	if contacted.Load() {
		t.Fatal("the unlisted redirect target was contacted")
	}
	reason, requeueAfter, asErr := classifyFetchError(fetchErr, 4*time.Hour)
	if reason != reasonSourceHostNotAllowed || requeueAfter != 4*time.Hour || asErr {
		t.Fatalf("classifyFetchError(%v) = (%s, %s, %v), want (%s, 4h0m0s, false)",
			fetchErr, reason, requeueAfter, asErr, reasonSourceHostNotAllowed)
	}
}

// TestSourceHostAllowlist_RedirectRefusalServesCache checks that the failed fetch and the
// backoff that replays it both serve the cache under SourceHostNotAllowed.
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
	for name, o := range map[string]ommFetchOutcome{"failed fetch": fetched, "backoff replay": replayed} {
		if !o.servedCacheOnError || o.serveReason != reasonSourceHostNotAllowed {
			t.Errorf("%s: servedCacheOnError=%v serveReason=%q, want true and %q",
				name, o.servedCacheOnError, o.serveReason, reasonSourceHostNotAllowed)
		}
	}
}
