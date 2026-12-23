/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package ephemeris

import (
	"context"
	"testing"
	"time"

	"github.com/akhenakh/sgp4"
)

// TestPredictPasses_DecayingSatelliteKeepsEarlierPasses: SGP4 stops propagating this element
// set about 65h after epoch while it is above the station, which fails GeneratePasses for the
// whole week. The passes before that point must still be returned.
func TestPredictPasses_DecayingSatelliteKeepsEarlierPasses(t *testing.T) {
	omm := sgp4.OMM{
		ObjectName: "DECAYING", ObjectID: "2026-001A", EpochStr: "2026-12-18T00:00:00.000000",
		MeanMotion: 16.3, Eccentricity: 0.0005, Inclination: 53, ClassificationType: "U",
		NoradCatID: 99999, ElementSetNo: 999, BStar: 0.002,
	}
	gs := GroundStation{Name: "gs", Latitude: 40, Longitude: 40}
	tle, err := omm.ToTLE()
	if err != nil {
		t.Fatal(err)
	}
	start := tle.EpochTime()
	stop := start.Add(7 * 24 * time.Hour)
	if _, err := tle.GeneratePasses(gs.Latitude, gs.Longitude, 0, start, stop, DefaultStepSeconds); err == nil {
		t.Fatal("precondition: GeneratePasses was expected to fail for this element set and station")
	}
	limit := lastPropagatable(tle, start, stop)
	if !limit.Before(stop) {
		t.Fatal("precondition: SGP4 was expected to stop propagating before the window ends")
	}

	passes, err := PredictPasses(context.Background(), []sgp4.OMM{omm}, []GroundStation{gs},
		10, stop.Sub(start), nil, start)
	if err != nil || len(passes) == 0 {
		t.Fatalf("PredictPasses = %d passes, %v; want the passes before %s", len(passes), err, limit)
	}
	for _, p := range passes {
		if p.LOS.After(limit) {
			t.Errorf("pass %s-%s ends after the last propagatable time %s", p.AOS, p.LOS, limit)
		}
	}
}

// SGP4 reports this set decayed after five hours, then returns positions again.
func TestPredictPasses_NoPassAfterPropagationFails(t *testing.T) {
	omm := sgp4.OMM{
		ObjectName: "DECAYED", ObjectID: "2026-002A", EpochStr: "2026-12-03T09:52:23.306095",
		NoradCatID: 2, MeanMotion: 16.184669979974796, Eccentricity: 0.00022048630469325036,
		Inclination: 53.75475084035492, RAOfAscNode: 154.43272400476687,
		ArgOfPericenter: 182.5770458824355, MeanAnomaly: 20.03224062841957, BStar: 0.026421798601056798,
	}
	station := GroundStation{Name: "gs", Latitude: 64.1, Longitude: -21.9}
	start := time.Unix(1796291543, 0).UTC()
	stop := start.Add(24 * time.Hour)
	tle, err := omm.ToTLE()
	if err != nil {
		t.Fatal(err)
	}
	limit := lastPropagatable(tle, start, stop)
	if !limit.Before(stop) {
		t.Fatal("the element set no longer stops propagating; pick another")
	}

	// An hour past the limit the set does not propagate, so nothing at all is published.
	for _, from := range []time.Time{start, limit.Add(time.Hour)} {
		passes, err := PredictPasses(context.Background(), []sgp4.OMM{omm}, []GroundStation{station},
			0, 24*time.Hour, nil, from)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range passes {
			if from.After(limit) || p.LOS.After(limit) {
				t.Errorf("from %v: window %v to %v after propagation failed past %v", from, p.AOS, p.LOS, limit)
			}
		}
	}
}
