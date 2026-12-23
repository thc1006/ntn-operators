/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package ephemeris

import (
	"bytes"
	"math"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/akhenakh/sgp4"
	"github.com/go-logr/logr"
)

// validLEO is a physically-sound ISS-like element set (the baseline each case mutates one field of).
func validLEO() sgp4.OMM {
	return sgp4.OMM{
		NoradCatID: 25544, ObjectName: "ISS",
		MeanMotion: 15.5, Eccentricity: 0.0007, Inclination: 51.6,
		RAOfAscNode: 120.0, ArgOfPericenter: 80.0, MeanAnomaly: 280.0,
	}
}

func TestValidOMM(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*sgp4.OMM)
		ok   bool
	}{
		{"valid LEO", func(*sgp4.OMM) {}, true},
		{"NaN inclination", func(o *sgp4.OMM) { o.Inclination = math.NaN() }, false},
		{"Inf mean motion", func(o *sgp4.OMM) { o.MeanMotion = math.Inf(1) }, false},
		{"NaN bstar", func(o *sgp4.OMM) { o.BStar = math.NaN() }, false},
		{"eccentricity >= 1 (hyperbolic)", func(o *sgp4.OMM) { o.Eccentricity = 1.2 }, false},
		{"eccentricity negative", func(o *sgp4.OMM) { o.Eccentricity = -0.01 }, false},
		{"eccentricity 0 (circular) is ok", func(o *sgp4.OMM) { o.Eccentricity = 0 }, true},
		{"inclination > 180", func(o *sgp4.OMM) { o.Inclination = 200 }, false},
		{"inclination 180 (retrograde) is ok", func(o *sgp4.OMM) { o.Inclination = 180 }, true},
		{"mean motion 0", func(o *sgp4.OMM) { o.MeanMotion = 0 }, false},
		{"mean motion negative", func(o *sgp4.OMM) { o.MeanMotion = -1 }, false},
		{"angle just under a turn is ok", func(o *sgp4.OMM) { o.MeanAnomaly = 359.999 }, true},
		{"negative angle within a turn is ok", func(o *sgp4.OMM) { o.RAOfAscNode = -90 }, true},
		{"argument of pericenter past a turn", func(o *sgp4.OMM) { o.ArgOfPericenter = 1e300 }, false},
		{"RAAN past a turn", func(o *sgp4.OMM) { o.RAOfAscNode = 361 }, false},
		{"mean anomaly past a turn", func(o *sgp4.OMM) { o.MeanAnomaly = -361 }, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := validLEO()
			tc.mut(&o)
			err := validOMM(o)
			if tc.ok && err != nil {
				t.Fatalf("want valid, got error: %v", err)
			}
			if !tc.ok && err == nil {
				t.Fatal("want invalid, got nil")
			}
		})
	}
}

// TestFilterValidOMMs_DropsOnlyInvalid pins the pool behaviour: a malformed member is dropped while the
// valid members survive, so one bad element set never poisons or discards a whole constellation.
func TestFilterValidOMMs_DropsOnlyInvalid(t *testing.T) {
	good1 := validLEO()
	good1.NoradCatID = 111
	good2 := validLEO()
	good2.NoradCatID = 222
	bad := validLEO()
	bad.NoradCatID = 999
	bad.Eccentricity = 2.0 // hyperbolic -> must be dropped

	out := filterValidOMMs(logr.Discard(), []sgp4.OMM{good1, bad, good2})
	if len(out) != 2 {
		t.Fatalf("want the 2 valid members kept, got %d", len(out))
	}
	for _, o := range out {
		if o.NoradCatID == 999 {
			t.Fatal("the hyperbolic element set must have been dropped")
		}
	}
}

// TestParseValidOMMs_DropsInvalidFromJSON pins the SHARED validated entry point used by the CelesTrak
// fetch, the Space-Track fetch, and the durable-cache restore: garbage that parses as valid JSON is
// dropped at parse time, so no entry path can feed SGP4 a malformed element set.
func TestParseValidOMMs_DropsInvalidFromJSON(t *testing.T) {
	body := []byte(`[
	  {
	    "OBJECT_NAME":"GOOD", "EPOCH":"2026-04-17T00:00:00.000000", "MEAN_MOTION":12.85,
	    "ECCENTRICITY":0.001, "INCLINATION":87.9, "RA_OF_ASC_NODE":100.0,
	    "ARG_OF_PERICENTER":90.0, "MEAN_ANOMALY":270.0, "NORAD_CAT_ID":111, "BSTAR":0.0001
	  },
	  {
	    "OBJECT_NAME":"HYPERBOLIC", "EPOCH":"2026-04-17T00:00:00.000000", "MEAN_MOTION":12.85,
	    "ECCENTRICITY":2.0, "INCLINATION":87.9, "RA_OF_ASC_NODE":100.0,
	    "ARG_OF_PERICENTER":90.0, "MEAN_ANOMALY":270.0, "NORAD_CAT_ID":999, "BSTAR":0.0001
	  }
	]`)
	omms, err := ParseValidOMMs(logr.Discard(), bytes.NewReader(body))
	if err != nil {
		t.Fatalf("ParseValidOMMs: %v", err)
	}
	if len(omms) != 1 || omms[0].NoradCatID != 111 {
		t.Fatalf("must keep only the valid member (NORAD 111), got %d: %+v", len(omms), omms)
	}
}

// Space-Track quotes numbers, so both spellings must give the same element set.
func TestParseValidOMMs_QuotedNumbers(t *testing.T) {
	bare := `[{"OBJECT_NAME":"A","EPOCH":"2026-04-17T00:00:00.000000","MEAN_MOTION":12.85,
	"ECCENTRICITY":0.001,"INCLINATION":87.9,"RA_OF_ASC_NODE":100.5,"ARG_OF_PERICENTER":90.5,
	"MEAN_ANOMALY":270.5,"EPHEMERIS_TYPE":2,"NORAD_CAT_ID":100001,"ELEMENT_SET_NO":999,
	"REV_AT_EPOCH":1000,"BSTAR":-0.0001,"MEAN_MOTION_DOT":1.5e-6,"MEAN_MOTION_DDOT":2.5e-9}]`
	quoted := regexp.MustCompile(`("[A-Z_]+":)(-?[0-9][0-9.e-]*)`).ReplaceAllString(bare, `$1"$2"`)

	want, err := ParseValidOMMs(logr.Discard(), strings.NewReader(bare))
	if err != nil || len(want) != 1 {
		t.Fatalf("bare numbers: %d element sets, %v", len(want), err)
	}
	got, err := ParseValidOMMs(logr.Discard(), strings.NewReader(quoted))
	if err != nil {
		t.Fatalf("quoted numbers: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("quoted = %+v, bare = %+v", got, want)
	}
	// The library's decoder reads the bare form; a field missing from gpRecord would differ.
	if ref, err := sgp4.ParseOMMs([]byte(bare)); err != nil || !reflect.DeepEqual(want, ref) {
		t.Fatalf("got %+v, sgp4 reads %+v (%v)", want, ref, err)
	}

	bad := `[{"MEAN_MOTION":"` + strings.Repeat("x", 40_000) + `"}]`
	if _, err := ParseValidOMMs(logr.Discard(), strings.NewReader(bad)); err == nil || len(err.Error()) > 200 {
		t.Fatalf("want a short error for a non-numeric string, got %.300v", err)
	}
}
