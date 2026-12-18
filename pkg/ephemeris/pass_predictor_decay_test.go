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
	"testing"
	"time"

	"github.com/akhenakh/sgp4"
)

// TestPredictSingle_DecayingSatelliteKeepsEarlierPasses: SGP4 stops propagating this element
// set about 65h after epoch while it is above the station, which fails GeneratePasses for the
// whole week. The passes before that point must still be returned.
func TestPredictSingle_DecayingSatelliteKeepsEarlierPasses(t *testing.T) {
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

	passes, err := predictSingle(omm, gs, start, stop, 10)
	if err != nil || len(passes) == 0 {
		t.Fatalf("predictSingle = %d passes, %v; want the passes before %s", len(passes), err, limit)
	}
	for _, p := range passes {
		if p.LOS.After(limit) {
			t.Errorf("pass %s-%s ends after the last propagatable time %s", p.AOS, p.LOS, limit)
		}
	}
}
