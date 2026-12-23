package ephemeris

import (
	"context"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/akhenakh/sgp4"
)

// The repeated hour of a fall-back transition names two instants for one wall clock time.
func TestPredictPasses_StartZoneDoesNotMoveWindows(t *testing.T) {
	london, err := time.LoadLocation("Europe/London")
	if err != nil {
		t.Fatal(err)
	}
	omms := []sgp4.OMM{{
		ObjectName: "ISS", EpochStr: "2026-10-24T01:30:00", NoradCatID: 25544, MeanMotion: 15.49315858,
		Eccentricity: 0.00045965, Inclination: 51.6332, RAOfAscNode: 288.5889,
		ArgOfPericenter: 205.0015, MeanAnomaly: 155.0751, BStar: 0.000156,
	}}
	stations := []GroundStation{{Name: "gs", Latitude: 25.033, Longitude: -109}}
	start := time.Date(2026, 10, 24, 13, 30, 0, 0, time.UTC)

	predict := func(s time.Time) []PassResult {
		passes, err := PredictPasses(context.Background(), omms, stations, 0, 24*time.Hour, nil, s)
		if err != nil {
			t.Fatal(err)
		}
		return passes
	}
	want, got := predict(start), predict(start.In(london))
	if len(got) != len(want) || len(want) == 0 {
		t.Fatalf("got %d windows, want %d", len(got), len(want))
	}
	for i := range want {
		if !got[i].AOS.Equal(want[i].AOS) || !got[i].LOS.Equal(want[i].LOS) {
			t.Errorf("window %d: got %v to %v, want %v to %v", i, got[i].AOS.UTC(), got[i].LOS.UTC(), want[i].AOS, want[i].LOS)
		}
	}
}
