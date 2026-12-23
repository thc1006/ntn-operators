/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package metrics

import (
	"compress/gzip"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/thc1006/ntn-operators/pkg/netutil"
)

func TestClientPool_RefusesAnOversizedResponse(t *testing.T) {
	const reply = `{"status":"success","data":{"resultType":"scalar","result":[0,"1"]}}`
	for _, tc := range []struct {
		name    string
		padding int
		wantErr error
	}{
		{name: "at the limit", padding: maxResponseBytes - len(reply)},
		{name: "over the limit", padding: maxResponseBytes - len(reply) + 1, wantErr: errResponseTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Gzip keeps the wire size far under the limit.
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Content-Encoding", "gzip")
				zw := gzip.NewWriter(w)
				defer func() { _ = zw.Close() }()
				_, _ = zw.Write([]byte(reply + strings.Repeat(" ", tc.padding)))
			}))
			defer srv.Close()

			allow := netutil.ParseEndpointAllowlist("127.0.0.1")
			c, err := NewClientPool(WithSafeClient(allow)).Get(srv.URL)
			if err != nil {
				t.Fatal(err)
			}
			_, err = c.Query(context.Background(), "up", time.Now())
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Query error = %v, want %v", err, tc.wantErr)
			}
		})
	}
}
