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
