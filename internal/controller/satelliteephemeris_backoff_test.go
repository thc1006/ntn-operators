/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package controller

import (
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

var _ = Describe("a failed first fetch", func() {
	// Each step is how far the clock moves before a reconcile, and the requests sent by then.
	type step struct {
		advance  time.Duration
		requests int32
	}
	DescribeTable("is not repeated before its retry delay",
		func(name string, answer http.HandlerFunc, steps []step) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				answer(w, r)
			}))
			defer server.Close()

			eph := &ntnv1alpha1.SatelliteEphemeris{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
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
			for i, s := range steps {
				now = now.Add(s.advance)
				// A transient failure is also returned as an error, which is not what is counted here.
				res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(eph)})
				Expect(requests.Load()).To(Equal(s.requests), "step %d", i)
				if i == 0 && err == nil {
					Expect(res.RequeueAfter).To(Equal(4 * time.Hour))
				}
			}
		},
		Entry("404: once per refresh interval", "backoff-not-found",
			http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) }),
			[]step{{0, 1}, {0, 1}, {3 * time.Hour, 1}, {time.Hour, 2}}),
		Entry("503: not for 15 minutes", "backoff-unavailable",
			http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }),
			[]step{{0, 1}, {14 * time.Minute, 1}, {time.Minute, 2}, {14 * time.Minute, 2}}),
		Entry("no response: 1m, 2m, up to 15m", "backoff-no-response",
			http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }),
			[]step{{0, 1}, {0, 1}, {time.Minute, 2}, {time.Minute, 2}, {time.Minute, 3},
				{4 * time.Minute, 4}, {8 * time.Minute, 5}, {15 * time.Minute, 6}, {15 * time.Minute, 7}}),
	)
})
