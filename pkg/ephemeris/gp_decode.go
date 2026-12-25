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
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/akhenakh/sgp4"
)

// A parsed element set takes far more memory than a short JSON object, so a response is
// bounded in element sets as well as bytes. The public catalogue has about 35,000 in orbit.
const (
	maxElementSets     = 60_000
	maxElementSetBytes = 64 * 1024
	// Real names and IDs are tens of bytes, and accepted ones stay cached.
	maxStringBytes = 256
)

// decodeOMMs reads a JSON array one element at a time, so the body is never held whole.
func decodeOMMs(r io.Reader) ([]sgp4.OMM, error) {
	body := &io.LimitedReader{R: r, N: maxResponseBody + 1}
	window := &windowReader{r: body, end: maxElementSetBytes}
	omms, err := decodeArray(json.NewDecoder(window), window)
	if body.N == 0 {
		return nil, fmt.Errorf("%w: response body exceeds %d bytes limit", ErrUnusableAnswer, maxResponseBody)
	}
	return omms, err
}

func decodeArray(dec *json.Decoder, window *windowReader) ([]sgp4.OMM, error) {
	dec.UseNumber() // or Token quotes an oversized number in its error
	start, err := dec.Token()
	// A cut array never fails like this on its first token.
	if _, syntax := errors.AsType[*json.SyntaxError](err); syntax {
		return nil, fmt.Errorf("%w: not a JSON array: %w", ErrUnusableAnswer, err)
	}
	if err != nil {
		return nil, err
	}
	if start != json.Delim('[') {
		return nil, fmt.Errorf("%w: not a JSON array", ErrUnusableAnswer)
	}
	var omms []sgp4.OMM
	for dec.More() {
		if len(omms) == maxElementSets {
			return nil, fmt.Errorf("%w: more than %d element sets", ErrUnusableAnswer, maxElementSets)
		}
		var rec gpRecord
		if err := dec.Decode(&rec); err != nil {
			return nil, err
		}
		o := rec.omm()
		if len(o.ObjectName)+len(o.ObjectID)+len(o.EpochStr)+len(o.ClassificationType)+
			len(o.CenterName)+len(o.RefFrame)+len(o.TimeSystem)+len(o.MeanElementTheory) > maxStringBytes {
			return nil, fmt.Errorf("%w: element set strings exceed %d bytes", ErrUnusableAnswer, maxStringBytes)
		}
		omms = append(omms, o)
		window.end = dec.InputOffset() + maxElementSetBytes
	}
	if _, err := dec.Token(); err != nil { // the closing bracket
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		if err != nil {
			return nil, fmt.Errorf("after the JSON array: %w", err)
		}
		return nil, errors.New("data after the JSON array")
	}
	return omms, nil
}

// windowReader stops at end, which the caller moves forward after each element set.
type windowReader struct {
	r      io.Reader
	n, end int64
}

func (w *windowReader) Read(p []byte) (int, error) {
	if w.n >= w.end {
		return 0, fmt.Errorf("%w: element set exceeds %d bytes", ErrUnusableAnswer, maxElementSetBytes)
	}
	p = p[:min(int64(len(p)), w.end-w.n)]
	n, err := w.r.Read(p)
	w.n += int64(n)
	return n, err
}
