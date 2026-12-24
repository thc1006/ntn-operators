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
	"reflect"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"
)

func readYAML(t *testing.T, path string, into any) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(b, into); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}

// TestBundleMetricsObjects checks the bundle's metrics Service and reader ClusterRole against
// config/, and that the Service selects the CSV's pod.
func TestBundleMetricsObjects(t *testing.T) {
	var service, wantService corev1.Service
	readYAML(t, "../bundle/manifests/ntn-operators-controller-manager-metrics-service_v1_service.yaml", &service)
	readYAML(t, "../config/default/metrics_service.yaml", &wantService)
	if service.Name != "ntn-operators-"+wantService.Name || !reflect.DeepEqual(service.Spec, wantService.Spec) {
		t.Errorf("bundle Service %s %+v differs from config/default: %+v", service.Name, service.Spec, wantService.Spec)
	}

	var csv struct {
		Spec struct {
			Install struct {
				Spec struct {
					Deployments []struct {
						Spec appsv1.DeploymentSpec `json:"spec"`
					} `json:"deployments"`
				} `json:"spec"`
			} `json:"install"`
		} `json:"spec"`
	}
	readYAML(t, "../bundle/manifests/ntn-operators.clusterserviceversion.yaml", &csv)
	if n := len(csv.Spec.Install.Spec.Deployments); n != 1 {
		t.Fatalf("CSV has %d deployments, want the manager only", n)
	}
	labels := csv.Spec.Install.Spec.Deployments[0].Spec.Template.Labels
	for key, value := range service.Spec.Selector {
		if labels[key] != value {
			t.Errorf("Service selects %s=%s, which the CSV's pod does not have", key, value)
		}
		if service.Labels[key] != value {
			t.Errorf("bundle Service lacks the %s=%s label that a ServiceMonitor selects", key, value)
		}
	}
	for _, arg := range csv.Spec.Install.Spec.Deployments[0].Spec.Template.Spec.Containers[0].Args {
		if strings.HasPrefix(arg, "--metrics-bind-address=") && arg != "--metrics-bind-address=:8443" {
			t.Errorf("CSV sets %s, but the Service targets 8443", arg)
		}
	}

	var role, wantRole rbacv1.ClusterRole
	readYAML(t, "../bundle/manifests/ntn-operators-olm-metrics-reader"+
		"_rbac.authorization.k8s.io_v1_clusterrole.yaml", &role)
	readYAML(t, "../config/rbac/metrics_reader_role.yaml", &wantRole)
	// Not the chart's name: OLM leaves the role behind on uninstall, and helm install then fails on it.
	if role.Name != "ntn-operators-olm-"+wantRole.Name || !reflect.DeepEqual(role.Rules, wantRole.Rules) {
		t.Errorf("bundle ClusterRole %s %v differs from config/rbac: %v", role.Name, role.Rules, wantRole.Rules)
	}
	if len(role.Labels) != 0 || role.AggregationRule != nil {
		t.Error("bundle ClusterRole must not aggregate into other roles")
	}
}

// TestServiceMonitorsHonorLabels guards honorLabels, without which Prometheus renames the CR's
// namespace label to exported_namespace and the alerts read the operator's.
func TestServiceMonitorsHonorLabels(t *testing.T) {
	for _, path := range []string{
		"../config/prometheus/monitor.yaml",
		"../dist/chart/templates/monitoring/servicemonitor.yaml",
	} {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), "\n      honorLabels: true\n") {
			t.Errorf("%s: the endpoint does not set honorLabels: true", path)
		}
	}
}
