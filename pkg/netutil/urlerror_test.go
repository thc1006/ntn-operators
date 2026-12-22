/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package netutil

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestRedactURLError_RefusedRedirect: a refused redirect's error keeps its cause but not the
// password, path or query of the Location it was refused for.
func TestRedactURLError_RefusedRedirect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "https://user:secret@unlisted.example/gp.json?token=abc123")
		w.WriteHeader(http.StatusFound)
	}))
	defer srv.Close()
	allow := ParseEndpointAllowlist("127.0.0.1")
	client := NewSafeHTTPClient(5*time.Second, WithPrivateHostAllowlist(allow), WithRedirectHostAllowlist(allow))

	_, err := client.Get(srv.URL)
	if err == nil {
		t.Fatal("expected the redirect to be refused")
	}
	err = fmt.Errorf("executing request: %w", RedactURLError(err))
	msg := err.Error()
	for _, leaked := range []string{"secret", "user", "gp.json", "token"} {
		if strings.Contains(msg, leaked) {
			t.Errorf("error %q still contains %q", msg, leaked)
		}
	}
	if !strings.Contains(msg, `"https://unlisted.example"`) {
		t.Errorf("error %q does not name the refused host", msg)
	}
	if !errors.Is(err, ErrEndpointNotAllowed) {
		t.Errorf("error %q lost ErrEndpointNotAllowed", msg)
	}
}

// TestRedactURLError_BadLocation: net/http quotes a Location it cannot parse in the error.
func TestRedactURLError_BadLocation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "http://user:secret@unlisted.example/%zz?token=abc123")
		w.WriteHeader(http.StatusFound)
	}))
	defer srv.Close()
	client := NewSafeHTTPClient(5*time.Second, WithPrivateHostAllowlist(ParseEndpointAllowlist("127.0.0.1")))

	_, err := client.Get(srv.URL)
	if err == nil {
		t.Fatal("expected the Location to be rejected")
	}
	if msg := RedactURLError(err).Error(); strings.Contains(msg, "secret") || strings.Contains(msg, "token") ||
		!strings.Contains(msg, errBadLocation.Error()) {
		t.Errorf("got %q, want the parse failure without the Location's password or query", msg)
	}
}

func TestRedactURLError_Other(t *testing.T) {
	if RedactURLError(nil) != nil {
		t.Error("nil error changed")
	}
	plain := errors.New("plain")
	if got := RedactURLError(plain); got != plain {
		t.Errorf("non-URL error changed to %v", got)
	}
	if got := schemeHost("/next?token=abc"); got != "" {
		t.Errorf("relative Location gives %q, want empty", got)
	}
}
