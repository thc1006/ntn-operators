/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package controller

import (
	"context"
	"testing"
	"time"

	"github.com/akhenakh/sgp4"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	ntnv1alpha1 "github.com/thc1006/ntn-operators/api/v1alpha1"
	"github.com/thc1006/ntn-operators/pkg/ephemeris"
)

// TestEffectivePassHorizon pins #233: the pass-prediction horizon defaults when unset (0), is
// REJECTED when negative (a config error, not silently defaulted — round-2 review), and is clamped
// to maxPassHorizon otherwise, so an unbounded horizon cannot stall the reconcile. Mutations:
// dropping the maxPassHorizon ceiling lets the 30-day case through; treating negative as 24h (the
// pre-fix behaviour) makes the negative case return no error — both fail here.
func TestEffectivePassHorizon(t *testing.T) {
	cases := []struct {
		name        string
		raw         time.Duration
		want        time.Duration
		wantClamped bool
		wantErr     bool
	}{
		{"unset defaults to 24h", 0, 24 * time.Hour, false, false},
		{"negative is rejected", -time.Hour, 0, false, true},
		{"one nanosecond negative is rejected", -time.Nanosecond, 0, false, true},
		{"within bound is unchanged", 12 * time.Hour, 12 * time.Hour, false, false},
		{"exactly at max is unchanged", maxPassHorizon, maxPassHorizon, false, false},
		{"just over max is clamped", maxPassHorizon + time.Nanosecond, maxPassHorizon, true, false},
		{"30 days is clamped", 30 * 24 * time.Hour, maxPassHorizon, true, false},
		{"very large duration is clamped", 1<<62 - 1, maxPassHorizon, true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, clamped, err := effectivePassHorizon(c.raw)
			if (err != nil) != c.wantErr {
				t.Fatalf("effectivePassHorizon(%v) err = %v, wantErr %v", c.raw, err, c.wantErr)
			}
			if c.wantErr {
				return // on error, horizon/clamped are not meaningful
			}
			if got != c.want || clamped != c.wantClamped {
				t.Fatalf("effectivePassHorizon(%v) = (%v, %v), want (%v, %v)",
					c.raw, got, clamped, c.want, c.wantClamped)
			}
		})
	}
}

// TestHandlePassPrediction_SweepsNoFurtherThanTheMaximumHorizon checks that the sweep uses
// the clamped horizon; TestEffectivePassHorizon covers only the clamp (#233).
func TestHandlePassPrediction_SweepsNoFurtherThanTheMaximumHorizon(t *testing.T) {
	gs := &ntnv1alpha1.GroundStationLifecycle{
		ObjectMeta: metav1.ObjectMeta{Name: "gs-taipei", Namespace: "default"},
		Spec: ntnv1alpha1.GroundStationLifecycleSpec{
			Deployment: ntnv1alpha1.DeploymentSpec{Location: ntnv1alpha1.GeoLocation{Lat: "25.0330", Lon: "121.5654"}},
		},
	}
	eph := &ntnv1alpha1.SatelliteEphemeris{
		ObjectMeta: metav1.ObjectMeta{Name: "e", Namespace: "default"},
		Spec: ntnv1alpha1.SatelliteEphemerisSpec{
			Source: ntnv1alpha1.EphemerisSource{Type: "CelesTrak", URL: "https://celestrak.org/x"},
			PassPrediction: &ntnv1alpha1.PassPredictionSpec{
				GroundStations: []string{gs.Name}, MinElevation: "10",
				Horizon: metav1.Duration{Duration: 30 * 24 * time.Hour},
			},
		},
	}
	sch := makeScheme(t)
	r := &SatelliteEphemerisReconciler{
		Client: fake.NewClientBuilder().WithScheme(sch).WithObjects(gs).Build(),
		Scheme: sch, Recorder: events.NewFakeRecorder(10),
	}
	now := time.Now()
	if _, _, err := r.handlePassPrediction(context.Background(), eph,
		ephemeris.GPFetchResult{OMMs: []sgp4.OMM{issOMMForTest()}}, now); err != nil {
		t.Fatalf("predict: %v", err)
	}

	var latest time.Time
	for _, w := range eph.Status.NextPassWindows {
		if w.AOS.After(latest) {
			latest = w.AOS.Time
		}
	}
	// A week of ISS passes is well under MaxPassWindows, so the latest one marks the sweep's end.
	if latest.Before(now.Add(maxPassHorizon-24*time.Hour)) || latest.After(now.Add(maxPassHorizon)) {
		t.Errorf("latest window starts %s after now, want in the last day of %s", latest.Sub(now), maxPassHorizon)
	}
}
