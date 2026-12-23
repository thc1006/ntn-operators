/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package main

import (
	"os"
	"testing"

	"sigs.k8s.io/yaml"
)

// TestCSVLeavesUpgradeEdgesToSemver: community-operators runs this package in semver-mode and its
// CI rejects replaces and skips. skipRange is not a CSV field.
func TestCSVLeavesUpgradeEdgesToSemver(t *testing.T) {
	b, err := os.ReadFile("../bundle/manifests/ntn-operators.clusterserviceversion.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var csv struct {
		Spec map[string]any `json:"spec"`
	}
	if err := yaml.Unmarshal(b, &csv); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"replaces", "skips", "skipRange"} {
		if _, ok := csv.Spec[field]; ok {
			t.Errorf("CSV sets spec.%s", field)
		}
	}
}
