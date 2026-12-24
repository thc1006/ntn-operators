/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	ntnv1alpha1 "github.com/thc1006/ntn-operators/api/v1alpha1"
	"github.com/thc1006/ntn-operators/pkg/metrics"
)

type staticOMMCacheKey []byte

func (k staticOMMCacheKey) Load(context.Context) ([]byte, error) { return k, nil }

var testOMMKey = staticOMMCacheKey(bytes.Repeat([]byte{7}, ommCacheKeyBytes))

// forgedOMMCache builds the #410 forgery: a cache object made only from what anyone who can
// read the CR knows, with a recent fetched-at so it would be served without a fetch.
func forgedOMMCache(t *testing.T, eph *ntnv1alpha1.SatelliteEphemeris) *corev1.ConfigMap {
	t.Helper()
	data, err := json.Marshal(ommCachePayload(ommResultAt(time.Now()), eph))
	if err != nil {
		t.Fatal(err)
	}
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: eph.Namespace, Name: ommCacheConfigMapName(eph),
			Labels: map[string]string{ommCacheLabelKey: ommCacheLabelValue},
			Annotations: map[string]string{
				ommCacheAnnFetchKey:  fetchInputKey(eph.Spec),
				ommCacheAnnFetchedAt: time.Now().UTC().Format(time.RFC3339Nano),
				ommCacheAnnDigest:    ommDigest(data),
				ommCacheAnnUID:       string(eph.UID),
				ommCacheAnnCount:     strconv.Itoa(1),
			},
		},
		Data: map[string]string{ommCacheDataKey: string(data)},
	}
}

// TestOMMCache_RestoreRefusesForgery: a cache object the operator did not sign is never
// restored, whether it has no MAC, a MAC under another key, or one field changed after signing.
func TestOMMCache_RestoreRefusesForgery(t *testing.T) {
	otherKey := bytes.Repeat([]byte{9}, ommCacheKeyBytes)
	type forgery struct {
		name   string
		result string
		forge  func(cm *corev1.ConfigMap)
	}
	// Listed here, not taken from ommCacheMACAnnotations, so dropping one there fails this test.
	signed := []string{ommCacheAnnFetchKey, ommCacheAnnFetchedAt, ommCacheAnnDigest, ommCacheAnnUID,
		ommCacheAnnCount, ommCacheAnnETag, ommCacheAnnLastModified, ommCacheAnnSelection}
	cases := make([]forgery, 0, 4+len(signed))
	cases = append(cases,
		forgery{"no MAC", "refused_unsigned", func(*corev1.ConfigMap) {}},
		forgery{"MAC under another key", "refused_mac", func(cm *corev1.ConfigMap) {
			cm.Annotations[ommCacheAnnMAC] = ommCacheMAC(otherKey, cm)
		}},
		forgery{"MAC not hex", "refused_mac", func(cm *corev1.ConfigMap) { cm.Annotations[ommCacheAnnMAC] = "zz" }},
		forgery{"signed, then payload changed", "refused_mac", func(cm *corev1.ConfigMap) {
			cm.Annotations[ommCacheAnnMAC] = ommCacheMAC(testOMMKey, cm)
			cm.Data[ommCacheDataKey] += " "
		}},
	)
	for _, k := range signed {
		cases = append(cases, forgery{"signed, then " + k + " changed", "refused_mac", func(cm *corev1.ConfigMap) {
			cm.Annotations[ommCacheAnnMAC] = ommCacheMAC(testOMMKey, cm)
			cm.Annotations[k] += "x"
		}})
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sch := ommCacheScheme(t)
			eph := newOMMCacheEph("eph-forged-"+strconv.Itoa(i), types.UID("uid-forged-"+strconv.Itoa(i)))
			cli := fake.NewClientBuilder().WithScheme(sch).WithObjects(eph).Build()
			r := &SatelliteEphemerisReconciler{Client: cli, Scheme: sch, Recorder: events.NewFakeRecorder(50), OMMCacheKey: testOMMKey}
			cm := forgedOMMCache(t, eph)
			tc.forge(cm)
			if err := cli.Create(context.Background(), cm); err != nil {
				t.Fatal(err)
			}
			counter := metrics.OMMCacheRestoreTotal.WithLabelValues(eph.Namespace, eph.Name, tc.result)
			before := testutil.ToFloat64(counter)

			key := types.NamespacedName{Namespace: eph.Namespace, Name: eph.Name}
			if r.restoreOMMCache(context.Background(), ctrl.Request{NamespacedName: key}, eph, fetchInputKey(eph.Spec)) {
				t.Fatal("restored a cache object the operator did not sign")
			}
			if got := testutil.ToFloat64(counter) - before; got != 1 {
				t.Errorf("%s counted %v times, want 1", tc.result, got)
			}
		})
	}
}

// TestOMMCache_RestoreAcceptsSigned is the control for the forgery test: the same object signed
// with the operator's key restores.
func TestOMMCache_RestoreAcceptsSigned(t *testing.T) {
	sch := ommCacheScheme(t)
	eph := newOMMCacheEph("eph-signed", "uid-signed")
	cli := fake.NewClientBuilder().WithScheme(sch).WithObjects(eph).Build()
	r := &SatelliteEphemerisReconciler{Client: cli, Scheme: sch, Recorder: events.NewFakeRecorder(50), OMMCacheKey: testOMMKey}
	cm := forgedOMMCache(t, eph)
	cm.Annotations[ommCacheAnnMAC] = ommCacheMAC(testOMMKey, cm)
	if err := cli.Create(context.Background(), cm); err != nil {
		t.Fatal(err)
	}
	key := types.NamespacedName{Namespace: eph.Namespace, Name: eph.Name}
	if !r.restoreOMMCache(context.Background(), ctrl.Request{NamespacedName: key}, eph, fetchInputKey(eph.Spec)) {
		t.Fatal("a cache object signed with the operator's key was not restored")
	}
}

// TestOMMCache_NoKeyDisablesDurableCache: without a key nothing is written and nothing restored.
func TestOMMCache_NoKeyDisablesDurableCache(t *testing.T) {
	sch := ommCacheScheme(t)
	eph := newOMMCacheEph("eph-nokey", "uid-nokey")
	cli := fake.NewClientBuilder().WithScheme(sch).WithObjects(eph).Build()
	ctx := context.Background()
	signer := &SatelliteEphemerisReconciler{Client: cli, Scheme: sch, Recorder: events.NewFakeRecorder(50), OMMCacheKey: testOMMKey}
	signer.persistOMMCache(ctx, eph, ommResultAt(time.Now()), fetchInputKey(eph.Spec))

	r := &SatelliteEphemerisReconciler{Client: cli, Scheme: sch, Recorder: events.NewFakeRecorder(50)}
	key := types.NamespacedName{Namespace: eph.Namespace, Name: eph.Name}
	if r.restoreOMMCache(ctx, ctrl.Request{NamespacedName: key}, eph, fetchInputKey(eph.Spec)) {
		t.Fatal("restored without a key")
	}

	other := newOMMCacheEph("eph-nokey-2", "uid-nokey-2")
	r.persistOMMCache(ctx, other, ommResultAt(time.Now()), fetchInputKey(other.Spec))
	err := cli.Get(ctx, client.ObjectKey{Namespace: other.Namespace, Name: ommCacheConfigMapName(other)}, &corev1.ConfigMap{})
	if !apierrors.IsNotFound(err) {
		t.Fatalf("persisted without a key: get err = %v", err)
	}
}

// TestOMMCache_PersistSignsUnsignedObject: an object written before ADR 0014 with the same
// payload is rewritten with a MAC, not skipped as unchanged.
func TestOMMCache_PersistSignsUnsignedObject(t *testing.T) {
	sch := ommCacheScheme(t)
	eph := newOMMCacheEph("eph-upgrade", "uid-upgrade")
	cli := fake.NewClientBuilder().WithScheme(sch).WithObjects(eph).Build()
	ctx := context.Background()
	r := &SatelliteEphemerisReconciler{Client: cli, Scheme: sch, Recorder: events.NewFakeRecorder(50), OMMCacheKey: testOMMKey}
	result := ommResultAt(time.Now())
	r.persistOMMCache(ctx, eph, result, fetchInputKey(eph.Spec))

	cmKey := client.ObjectKey{Namespace: eph.Namespace, Name: ommCacheConfigMapName(eph)}
	cm := &corev1.ConfigMap{}
	if err := cli.Get(ctx, cmKey, cm); err != nil {
		t.Fatal(err)
	}
	delete(cm.Annotations, ommCacheAnnMAC) // as an older release wrote it
	if err := cli.Update(ctx, cm); err != nil {
		t.Fatal(err)
	}

	r.persistOMMCache(ctx, eph, result, fetchInputKey(eph.Spec))
	if err := cli.Get(ctx, cmKey, cm); err != nil {
		t.Fatal(err)
	}
	if !ommCacheMACValid(testOMMKey, cm) {
		t.Fatal("an unsigned object with an unchanged payload was left unsigned")
	}
}

func TestSecretOMMCacheKey_CreatesThenReuses(t *testing.T) {
	sch := ommCacheScheme(t)
	cli := fake.NewClientBuilder().WithScheme(sch).Build()
	ref := client.ObjectKey{Namespace: "ntn-system", Name: "omm-cache-key"}

	first, err := NewSecretOMMCacheKey(cli, cli, ref).Load(context.Background())
	if err != nil || len(first) != ommCacheKeyBytes {
		t.Fatalf("Load() = %d bytes, %v; want a new %d-byte key", len(first), err, ommCacheKeyBytes)
	}
	// Another replica, or a restart, reads the same key back.
	second, err := NewSecretOMMCacheKey(cli, cli, ref).Load(context.Background())
	if err != nil || !bytes.Equal(first, second) {
		t.Fatalf("second loader got a different key (err %v)", err)
	}
}

// TestSecretOMMCacheKey_LosesCreateRace: when another replica creates the Secret first, the
// loader uses that replica's key.
func TestSecretOMMCacheKey_LosesCreateRace(t *testing.T) {
	sch := ommCacheScheme(t)
	ref := client.ObjectKey{Namespace: "ntn-system", Name: "omm-cache-key"}
	winner := bytes.Repeat([]byte{3}, ommCacheKeyBytes)
	cli := fake.NewClientBuilder().WithScheme(sch).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			won := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ref.Namespace, Name: ref.Name},
				Data: map[string][]byte{ommCacheKeyDataKey: winner}}
			if err := c.Create(ctx, won); err != nil {
				return err
			}
			return apierrors.NewAlreadyExists(schema.GroupResource{Resource: "secrets"}, ref.Name)
		},
	}).Build()

	got, err := NewSecretOMMCacheKey(cli, cli, ref).Load(context.Background())
	if err != nil || !bytes.Equal(got, winner) {
		t.Fatalf("Load() = %x, %v; want the other replica's key", got, err)
	}
}

func TestSecretOMMCacheKey_RejectsShortKey(t *testing.T) {
	sch := ommCacheScheme(t)
	ref := client.ObjectKey{Namespace: "ntn-system", Name: "omm-cache-key"}
	short := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ref.Namespace, Name: ref.Name},
		Data: map[string][]byte{ommCacheKeyDataKey: []byte("short")}}
	cli := fake.NewClientBuilder().WithScheme(sch).WithObjects(short).Build()
	if _, err := NewSecretOMMCacheKey(cli, cli, ref).Load(context.Background()); err == nil {
		t.Fatal("accepted a 5-byte key")
	}
}

// TestSecretOMMCacheKey_SpacesRetries: a failed read is not repeated on every call.
func TestSecretOMMCacheKey_SpacesRetries(t *testing.T) {
	sch := ommCacheScheme(t)
	gets := 0
	cli := fake.NewClientBuilder().WithScheme(sch).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			gets++
			return apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "omm-cache-key", errors.New("rbac"))
		},
	}).Build()
	k := NewSecretOMMCacheKey(cli, cli, client.ObjectKey{Namespace: "ntn-system", Name: "omm-cache-key"})
	for range 3 {
		if _, err := k.Load(context.Background()); err == nil {
			t.Fatal("Load succeeded on a forbidden Secret")
		}
	}
	if gets != 1 {
		t.Fatalf("%d Secret reads in one retry window, want 1", gets)
	}
}

// TestOMMCacheMAC_BindsObject: a signed object copied to another name or namespace no longer
// verifies, on top of the UID check that also refuses it.
func TestOMMCacheMAC_BindsObject(t *testing.T) {
	cm := forgedOMMCache(t, newOMMCacheEph("eph-bind", "uid-bind"))
	cm.Annotations[ommCacheAnnMAC] = ommCacheMAC(testOMMKey, cm)
	for _, move := range []func(*corev1.ConfigMap){
		func(c *corev1.ConfigMap) { c.Name += "x" },
		func(c *corev1.ConfigMap) { c.Namespace += "x" },
	} {
		moved := cm.DeepCopy()
		move(moved)
		if ommCacheMACValid(testOMMKey, moved) {
			t.Errorf("MAC still valid for %s/%s", moved.Namespace, moved.Name)
		}
	}
}

// TestOMMCache_PersistRepairsTamperedObject: an object edited after signing is rewritten even
// when the new fetch has the same payload, rather than skipped as unchanged.
func TestOMMCache_PersistRepairsTamperedObject(t *testing.T) {
	sch := ommCacheScheme(t)
	eph := newOMMCacheEph("eph-tamper", "uid-tamper")
	cli := fake.NewClientBuilder().WithScheme(sch).WithObjects(eph).Build()
	ctx := context.Background()
	r := &SatelliteEphemerisReconciler{Client: cli, Scheme: sch, Recorder: events.NewFakeRecorder(50), OMMCacheKey: testOMMKey}
	result := ommResultAt(time.Now())
	r.persistOMMCache(ctx, eph, result, fetchInputKey(eph.Spec))

	cmKey := client.ObjectKey{Namespace: eph.Namespace, Name: ommCacheConfigMapName(eph)}
	cm := &corev1.ConfigMap{}
	if err := cli.Get(ctx, cmKey, cm); err != nil {
		t.Fatal(err)
	}
	cm.Data[ommCacheDataKey] = "[]" // the MAC annotation is left as it was
	if err := cli.Update(ctx, cm); err != nil {
		t.Fatal(err)
	}

	r.persistOMMCache(ctx, eph, result, fetchInputKey(eph.Spec))
	if err := cli.Get(ctx, cmKey, cm); err != nil {
		t.Fatal(err)
	}
	if cm.Data[ommCacheDataKey] == "[]" || !ommCacheMACValid(testOMMKey, cm) {
		t.Fatal("a tampered object with a stale MAC was left in place")
	}
}

// TestOMMCacheMAC_FieldBoundaries: moving bytes from one field to the next changes the MAC.
func TestOMMCacheMAC_FieldBoundaries(t *testing.T) {
	a := &corev1.ConfigMap{Data: map[string]string{ommCacheDataKey: "ab"},
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{ommCacheAnnFetchKey: "c"}}}
	b := &corev1.ConfigMap{Data: map[string]string{ommCacheDataKey: "a"},
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{ommCacheAnnFetchKey: "bc"}}}
	if ommCacheMAC(testOMMKey, a) == ommCacheMAC(testOMMKey, b) {
		t.Fatal("different field splits give the same MAC")
	}
}

// TestSecretOMMCacheKey_CancelledContextNotCached: one reconcile's cancelled context does not
// block key loading for the others.
func TestSecretOMMCacheKey_CancelledContextNotCached(t *testing.T) {
	sch := ommCacheScheme(t)
	cancelled := true
	cli := fake.NewClientBuilder().WithScheme(sch).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if cancelled {
				return ctx.Err()
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}).Build()
	k := NewSecretOMMCacheKey(cli, cli, client.ObjectKey{Namespace: "ntn-system", Name: "omm-cache-key"})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := k.Load(ctx); err == nil {
		t.Fatal("Load succeeded with a cancelled context")
	}
	cancelled = false
	if _, err := k.Load(context.Background()); err != nil {
		t.Fatalf("Load after a cancelled call: %v", err)
	}
}

type failingOMMCacheKey struct{}

func (failingOMMCacheKey) Load(context.Context) ([]byte, error) { return nil, errors.New("forbidden") }

// TestOMMCache_PersistCountsNoKeyOnlyOnFailure: a cache disabled at startup is not a persist
// failure; a key that cannot be loaded is.
func TestOMMCache_PersistCountsNoKeyOnlyOnFailure(t *testing.T) {
	sch := ommCacheScheme(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		key  OMMCacheKeyLoader
		want float64
	}{{"disabled", nil, 0}, {"load-fails", failingOMMCacheKey{}, 1}} {
		eph := newOMMCacheEph("eph-nokey-"+tc.name, types.UID("uid-nokey-"+tc.name))
		cli := fake.NewClientBuilder().WithScheme(sch).WithObjects(eph).Build()
		r := &SatelliteEphemerisReconciler{Client: cli, Scheme: sch, Recorder: events.NewFakeRecorder(50), OMMCacheKey: tc.key}
		counter := metrics.OMMCachePersistTotal.WithLabelValues(eph.Namespace, eph.Name, "skipped_no_key")
		before := testutil.ToFloat64(counter)
		r.persistOMMCache(ctx, eph, ommResultAt(time.Now()), fetchInputKey(eph.Spec))
		if got := testutil.ToFloat64(counter) - before; got != tc.want {
			t.Errorf("%s: skipped_no_key += %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestOMMCache_PersistRewritesSignedMismatch: a validly signed object whose label, owner UID or
// fetch key does not match is rewritten even when the payload is unchanged.
func TestOMMCache_PersistRewritesSignedMismatch(t *testing.T) {
	sch := ommCacheScheme(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		change func(*corev1.ConfigMap)
	}{
		{"label", func(cm *corev1.ConfigMap) { delete(cm.Labels, ommCacheLabelKey) }},
		{"uid", func(cm *corev1.ConfigMap) { cm.Annotations[ommCacheAnnUID] = "other-uid" }},
		{"fetch-key", func(cm *corev1.ConfigMap) { cm.Annotations[ommCacheAnnFetchKey] = "celestrak|https://old.example/" }},
	} {
		eph := newOMMCacheEph("eph-mismatch-"+tc.name, types.UID("uid-mismatch-"+tc.name))
		cli := fake.NewClientBuilder().WithScheme(sch).WithObjects(eph).Build()
		r := &SatelliteEphemerisReconciler{Client: cli, Scheme: sch, Recorder: events.NewFakeRecorder(50), OMMCacheKey: testOMMKey}
		result := ommResultAt(time.Now())
		r.persistOMMCache(ctx, eph, result, fetchInputKey(eph.Spec))

		cmKey := client.ObjectKey{Namespace: eph.Namespace, Name: ommCacheConfigMapName(eph)}
		cm := &corev1.ConfigMap{}
		if err := cli.Get(ctx, cmKey, cm); err != nil {
			t.Fatal(err)
		}
		tc.change(cm)
		cm.Annotations[ommCacheAnnMAC] = ommCacheMAC(testOMMKey, cm)
		if err := cli.Update(ctx, cm); err != nil {
			t.Fatal(err)
		}

		r.persistOMMCache(ctx, eph, result, fetchInputKey(eph.Spec))
		if err := cli.Get(ctx, cmKey, cm); err != nil {
			t.Fatal(err)
		}
		if cm.Labels[ommCacheLabelKey] != ommCacheLabelValue || cm.Annotations[ommCacheAnnUID] != string(eph.UID) ||
			cm.Annotations[ommCacheAnnFetchKey] != fetchInputKey(eph.Spec) {
			t.Errorf("%s: mismatched object left in place", tc.name)
		}
	}
}
