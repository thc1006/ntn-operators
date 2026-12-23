/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package controller

import (
	"errors"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	ntnv1alpha1 "github.com/thc1006/ntn-operators/api/v1alpha1"
)

var _ = Describe("a long upstream error in a condition", func() {
	It("is cut to fit, so the status is still written", func() {
		ns := &ntnv1alpha1.NTNSlice{
			ObjectMeta: metav1.ObjectMeta{Name: "long-message", Namespace: "default"},
			Spec: ntnv1alpha1.NTNSliceSpec{
				Tenant:          "acme-corp",
				TerrestrialPath: ntnv1alpha1.PathSpec{Provider: "p", APN: "internet", Priority: "primary"},
				SatellitePath: ntnv1alpha1.SatellitePathSpec{
					PathSpec:     ntnv1alpha1.PathSpec{Provider: "oneweb", Priority: "failover"},
					EphemerisRef: "missing",
				},
				FailoverPolicy: ntnv1alpha1.FailoverPolicy{Triggers: []string{"rsrp < -100"}},
			},
		}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, ns))).To(Succeed()) })

		// A two-byte rune, so the cut can land inside one.
		long := errors.New("x" + strings.Repeat("é", maxConditionMessage))
		r := &NTNSliceReconciler{
			Client: k8sClient, Scheme: k8sClient.Scheme(),
			ReaderProvider: fakeReaderProvider{reader: fakeReader{err: long}},
		}
		key := client.ObjectKeyFromObject(ns)
		for range 2 {
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
		}

		Expect(k8sClient.Get(ctx, key, ns)).To(Succeed())
		ready := meta.FindStatusCondition(ns.Status.Conditions, ntnv1alpha1.ConditionFailoverReady)
		Expect(ready).NotTo(BeNil())
		Expect(ready.Message).To(HaveLen(maxConditionMessage - 1))
	})
})
