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
	ntnv1alpha1 "github.com/thc1006/ntn-operators/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/thc1006/ntn-operators/pkg/ephemeris"
)

func TestPredictPassesSkipsImpossibleEpochs(t *testing.T) {
	sch := runtime.NewScheme()
	if err := ntnv1alpha1.AddToScheme(sch); err != nil {
		t.Fatal(err)
	}
	station := &ntnv1alpha1.GroundStationLifecycle{
		ObjectMeta: metav1.ObjectMeta{Name: "gs", Namespace: "ns"},
		Spec: ntnv1alpha1.GroundStationLifecycleSpec{Deployment: ntnv1alpha1.DeploymentSpec{
			Location: ntnv1alpha1.GeoLocation{Lat: "24.787", Lon: "120.997", Alt: "50"},
		}},
	}
	r := &SatelliteEphemerisReconciler{
		Client: fake.NewClientBuilder().WithScheme(sch).WithObjects(station).Build(),
	}
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

	// A 52 degree low orbit passes over the station several times a day.
	passes := func(epoch string) int {
		eph := &ntnv1alpha1.SatelliteEphemeris{
			ObjectMeta: metav1.ObjectMeta{Name: "eph", Namespace: "ns"},
			Spec: ntnv1alpha1.SatelliteEphemerisSpec{
				PassPrediction: &ntnv1alpha1.PassPredictionSpec{GroundStations: []string{"gs"}},
			},
		}
		omm := sgp4.OMM{
			ObjectName: "A", NoradCatID: 25544, EpochStr: epoch,
			MeanMotion: 15.5, Eccentricity: 0.001, Inclination: 51.6,
		}
		_, err := r.predictPasses(context.Background(), eph,
			ephemeris.GPFetchResult{OMMs: []sgp4.OMM{omm}}, now)
		if err != nil {
			return -1
		}
		return len(eph.Status.NextPassWindows)
	}

	for _, epoch := range []string{"2026-05-31T00:00:00", "2026-01-01T00:00:00"} {
		if passes(epoch) <= 0 {
			t.Errorf("epoch %s: no passes, want some", epoch)
		}
	}
	for _, epoch := range []string{"2400-01-01T00:00:00", "1500-01-01T00:00:00", "2026-06-03T00:00:00"} {
		// The only element set is unusable, so the prediction fails rather than finding none.
		if n := passes(epoch); n != -1 {
			t.Errorf("epoch %s: got %d passes, want an error", epoch, n)
		}
	}
}

func TestPredictable(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	in := []sgp4.OMM{
		{NoradCatID: 1, EpochStr: "1956-12-31T00:00:00"},
		{NoradCatID: 2, EpochStr: "1958-03-17T00:00:00"},
		{NoradCatID: 3, EpochStr: "not a date"},
	}
	got := predictable(now, in)
	if len(got) != 1 || got[0].NoradCatID != 2 {
		t.Errorf("kept %v, want only NORAD 2", got)
	}
	if len(in) != 3 || in[0].NoradCatID != 1 {
		t.Errorf("input was modified: %v", in)
	}
}
