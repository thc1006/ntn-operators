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
	"net/url"
	"strings"
)

// errBadLocation stands in for net/http's error for a Location that does not
// parse, which quotes the value in full and wraps nothing.
var errBadLocation = errors.New("failed to parse Location header")

// RedactURLError returns err, as (*http.Client).Do returned it, with the URL cut
// to scheme and host. When CheckRedirect refuses a redirect, net/http puts the
// raw Location value there, with any password and query. Call it before wrapping.
func RedactURLError(err error) error {
	var ue *url.Error
	if !errors.As(err, &ue) {
		return err
	}
	inner := ue.Err
	if inner != nil && strings.HasPrefix(inner.Error(), errBadLocation.Error()) {
		inner = errBadLocation
	}
	return &url.Error{Op: ue.Op, URL: schemeHost(ue.URL), Err: inner}
}

// schemeHost returns raw's scheme and host only, or "" when raw does not parse.
func schemeHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return (&url.URL{Scheme: u.Scheme, Host: u.Host}).String()
}
