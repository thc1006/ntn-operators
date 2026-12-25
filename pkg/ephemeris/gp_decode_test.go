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
	"errors"
	"io"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
)

// repeated is s n times over, without holding the copies.
func repeated(s string, n int) io.Reader {
	readers := make([]io.Reader, n)
	for i := range readers {
		readers[i] = strings.NewReader(s)
	}
	return io.MultiReader(readers...)
}

func array(element string, n int) io.Reader {
	return io.MultiReader(strings.NewReader("["), repeated(element+",", n-1), strings.NewReader(element+"]"))
}

func TestDecodeOMMs_Limits(t *testing.T) {
	long := `{"OBJECT_NAME":"` + strings.Repeat("a", maxElementSetBytes) + `"}`
	big := `{"COMMENT":"` + strings.Repeat("a", maxElementSetBytes/2) + `"}`
	name := `{"EPOCH":"` + strings.Repeat("a", maxStringBytes+1) + `"}`
	number := "1" + strings.Repeat("0", 40_000)
	for _, tc := range []struct {
		name     string
		body     io.Reader
		want     int
		wantErr  string
		unusable bool
	}{
		{name: "empty", body: strings.NewReader("[]")},
		// Well past the per-element window in total, which has to move with each element.
		{name: "many", body: array(`{"MEAN_MOTION":1}`, 20_000), want: 20_000},
		{name: "as many as allowed", body: array(`{}`, maxElementSets), want: maxElementSets},
		{name: "too many", unusable: true,
			body: array(`{}`, maxElementSets+1), wantErr: "more than " + strconv.Itoa(maxElementSets)},
		{name: "element too large", unusable: true, body: array(long, 1), wantErr: "element set exceeds"},
		{name: "gap too large", unusable: true,
			body:    strings.NewReader("[" + strings.Repeat(" ", 2*maxElementSetBytes) + "]"),
			wantErr: "element set exceeds"},
		{name: "body too large", unusable: true,
			body: array(big, 2*maxResponseBody/maxElementSetBytes+2), wantErr: "response body exceeds"},
		{name: "huge number", unusable: true, body: strings.NewReader(number), wantErr: "not a JSON array"},
		{name: "huge number after the array", body: strings.NewReader("[] " + number), wantErr: "after the JSON array"},
		{name: "text too long", unusable: true, body: array(name, 1), wantErr: "element set strings exceed"},
		// A connection that fails after "]" is not bad data.
		{name: "cut after the array", wantErr: context.DeadlineExceeded.Error(),
			body: io.MultiReader(strings.NewReader("[]"), iotest.ErrReader(context.DeadlineExceeded))},
		{name: "not an array", unusable: true, body: strings.NewReader(`{"error":"nope"}`), wantErr: "not a JSON array"},
		{name: "truncated", body: strings.NewReader(`[{}`), wantErr: "unexpected"},
		{name: "trailing data", body: strings.NewReader(`[] []`), wantErr: "after the JSON array"},
		{name: "no body", body: strings.NewReader(""), wantErr: "EOF"},
		{name: "read error", body: iotest.ErrReader(context.DeadlineExceeded), wantErr: context.DeadlineExceeded.Error()},
		{name: "plain text", unusable: true, body: strings.NewReader("No GP data found"), wantErr: "not a JSON array"},
		{name: "HTML page", unusable: true, body: strings.NewReader("<html></html>"), wantErr: "not a JSON array"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			omms, err := decodeOMMs(tc.body)
			if tc.wantErr == "" {
				if err != nil || len(omms) != tc.want {
					t.Fatalf("got %d element sets, %v; want %d", len(omms), err, tc.want)
				}
				return
			}
			// A status condition holds the error, so it must not grow with the body.
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || len(err.Error()) > 200 {
				t.Fatalf("error = %.200v, want %q in at most 200 bytes", err, tc.wantErr)
			}
			if errors.Is(err, ErrUnusableAnswer) != tc.unusable {
				t.Fatalf("errors.Is(%.200v, ErrUnusableAnswer), want %t", err, tc.unusable)
			}
		})
	}
}
