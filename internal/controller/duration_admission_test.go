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
	"os"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

// A stored duration Go cannot parse fails the informer's list, and the manager never syncs.
var _ = Describe("duration field admission (CEL)", func() {
	DescribeTable("accepts only Go durations",
		func(sample string, field ...string) {
			raw, err := os.ReadFile("../../config/samples/ntn_v1alpha1_" + sample + ".yaml")
			Expect(err).NotTo(HaveOccurred())
			for i, value := range []string{"1h30m", "1d", "3000000h"} {
				obj := &unstructured.Unstructured{}
				Expect(yaml.Unmarshal(raw, &obj.Object)).To(Succeed())
				obj.SetNamespace("default")
				obj.SetName(fmt.Sprintf("adm-duration-%s-%d", strings.ToLower(field[len(field)-1]), i))
				if field[1] == "metricsSource" {
					Expect(unstructured.SetNestedMap(obj.Object, map[string]any{
						"endpoint": "http://prometheus:9090",
						"queries":  map[string]any{"rsrp": "a", "sinr": "b", "latencyMs": "c"},
					}, "spec", "metricsSource", "prometheus")).To(Succeed())
				}
				Expect(unstructured.SetNestedField(obj.Object, value, field...)).To(Succeed())

				err := k8sClient.Create(ctx, obj)
				if value == "1h30m" {
					Expect(err).NotTo(HaveOccurred())
					Expect(k8sClient.Delete(ctx, obj)).To(Succeed())
					continue
				}
				Expect(apierrors.IsInvalid(err)).To(BeTrue(), "%s: %v", value, err)
				Expect(err.Error()).To(ContainSubstring(field[len(field)-1]))
			}
		},
		Entry("healthCheckInterval", "groundstationlifecycle", "spec", "monitoring", "healthCheckInterval"),
		Entry("horizon", "satelliteephemeris", "spec", "passPrediction", "horizon"),
		Entry("refreshInterval", "satelliteephemeris", "spec", "source", "refreshInterval"),
		Entry("queryTimeout", "ntnslice", "spec", "metricsSource", "prometheus", "queryTimeout"),
		Entry("maxLatencyBudget", "ntnslice", "spec", "qosMapping", "maxLatencyBudget"),
		Entry("switchbackDelay", "ntnslice", "spec", "failoverPolicy", "switchbackDelay"),
		Entry("minTerrestrialDwell", "ntnslice", "spec", "failoverPolicy", "minTerrestrialDwell"),
	)
})
