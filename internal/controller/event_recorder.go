/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package controller

import (
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
)

// maxEventNote is the API server's limit on an event note, in bytes.
const maxEventNote = 1024

// BoundEventNotes cuts long notes; the API server refuses such an event altogether.
func BoundEventNotes(r events.EventRecorder) events.EventRecorder { return boundedRecorder{r} }

type boundedRecorder struct{ events.EventRecorder }

func (r boundedRecorder) Eventf(
	regarding, related runtime.Object, eventtype, reason, action, note string, args ...any,
) {
	s := fmt.Sprintf(note, args...)
	if len(s) > maxEventNote {
		s = strings.ToValidUTF8(s[:maxEventNote], "")
	}
	r.EventRecorder.Eventf(regarding, related, eventtype, reason, action, "%s", s)
}
