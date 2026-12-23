/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package controller

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	ntnv1alpha1 "github.com/thc1006/ntn-operators/api/v1alpha1"
	"github.com/thc1006/ntn-operators/pkg/ephemeris"
)

var _ = Describe("a 304 for an object with no copy of the data", func() {
	It("fetches the body instead of reporting no satellites", func() {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("If-None-Match") == `"v1"` {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"v1"`)
			_, _ = fmt.Fprintf(w, `[{"OBJECT_NAME":"A","EPOCH":%q,"MEAN_MOTION":15.5,"ECCENTRICITY":0.001,`+
				`"INCLINATION":51.6,"NORAD_CAT_ID":25544}]`, time.Now().UTC().Format("2006-01-02T15:04:05"))
		}))
		defer server.Close()

		eph := &ntnv1alpha1.SatelliteEphemeris{
			ObjectMeta: metav1.ObjectMeta{Name: "cold-304", Namespace: "default"},
			Spec: ntnv1alpha1.SatelliteEphemerisSpec{Source: ntnv1alpha1.EphemerisSource{
				Type: "CelesTrak", URL: server.URL, RefreshInterval: metav1.Duration{Duration: 4 * time.Hour},
			}},
		}
		Expect(k8sClient.Create(ctx, eph)).To(Succeed())
		DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, eph))).To(Succeed()) })

		// What restoring another object's durable cache for this URL leaves behind.
		fetcher := ephemeris.NewCelesTrakFetcher(server.Client())
		fetcher.SeedConditionalCache(server.URL, `"v1"`, "")
		r := &SatelliteEphemerisReconciler{Client: k8sClient, Scheme: scheme.Scheme, Fetcher: fetcher}

		key := client.ObjectKeyFromObject(eph)
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, eph)).To(Succeed())
		Expect(eph.Status.SatelliteCount).To(Equal(1))
	})
})

var _ = Describe("a refused fetch with no cache", func() {
	It("waits for the refresh interval or a spec change", func() {
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			requests.Add(1)
			w.WriteHeader(http.StatusForbidden)
		}))
		defer server.Close()

		eph := &ntnv1alpha1.SatelliteEphemeris{
			ObjectMeta: metav1.ObjectMeta{Name: "refused-fetch", Namespace: "default"},
			Spec: ntnv1alpha1.SatelliteEphemerisSpec{Source: ntnv1alpha1.EphemerisSource{
				Type: "CelesTrak", URL: server.URL, RefreshInterval: metav1.Duration{Duration: 4 * time.Hour},
			}},
		}
		Expect(k8sClient.Create(ctx, eph)).To(Succeed())
		DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, eph))).To(Succeed()) })

		now := time.Now()
		r := &SatelliteEphemerisReconciler{
			Client: k8sClient, Scheme: scheme.Scheme,
			Fetcher: ephemeris.NewCelesTrakFetcher(server.Client()),
			Now:     func() time.Time { return now },
		}
		key := client.ObjectKeyFromObject(eph)
		run := func() int32 {
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			return requests.Load()
		}

		Expect(run()).To(BeEquivalentTo(1))
		Expect(run()).To(BeEquivalentTo(1))
		now = now.Add(5 * time.Hour)
		Expect(run()).To(BeEquivalentTo(2))

		Expect(k8sClient.Get(ctx, key, eph)).To(Succeed())
		eph.Spec.Source.RefreshInterval = metav1.Duration{Duration: 6 * time.Hour}
		Expect(k8sClient.Update(ctx, eph)).To(Succeed())
		Expect(run()).To(BeEquivalentTo(3))

		// A cache that turns up during the hold is served, stale or not.
		r.ommCache.Store(key, cachedFetch{
			result:   ephemeris.GPFetchResult{SatelliteCount: 1, FetchedAt: now.Add(-24 * time.Hour)},
			fetchKey: fetchInputKey(eph.Spec), uid: eph.UID,
		})
		Expect(run()).To(BeEquivalentTo(4))
		Expect(k8sClient.Get(ctx, key, eph)).To(Succeed())
		Expect(eph.Status.SatelliteCount).To(Equal(1))
	})
})
