/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package controller

import (
	"strings"
	"testing"
	"unicode/utf8"

	"k8s.io/client-go/tools/events"
)

func TestBoundEventNotes(t *testing.T) {
	fake := events.NewFakeRecorder(1)
	r := BoundEventNotes(fake)
	for name, c := range map[string]struct{ in, want string }{
		"short":    {"100% done", "100% done"},
		"long":     {strings.Repeat("a", 2000), strings.Repeat("a", 1024)},
		"mid-rune": {"a" + strings.Repeat("é", 600), "a" + strings.Repeat("é", 511)},
	} {
		r.Eventf(nil, nil, "Warning", "Reason", "Action", "%s", c.in)
		got := strings.TrimPrefix(<-fake.Events, "Warning Reason ")
		if got != c.want || !utf8.ValidString(got) {
			t.Errorf("%s: got %d bytes, want %d", name, len(got), len(c.want))
		}
	}
}
