package ephemeris

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestCelesTrakFetcher_SharesARecentDownload(t *testing.T) {
	const body = `[{"OBJECT_NAME":"A","NORAD_CAT_ID":1,"EPOCH":"2026-04-05T00:00:00","MEAN_MOTION":15,` +
		`"ECCENTRICITY":0.001,"INCLINATION":53}]`
	var requests int
	down := true
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		switch {
		case down:
			w.WriteHeader(http.StatusNotFound)
		case r.Header.Get("If-None-Match") != "":
			w.WriteHeader(http.StatusNotModified)
		default:
			w.Header().Set("ETag", `"v1"`)
			_, _ = fmt.Fprint(w, body)
		}
	}))
	t.Cleanup(server.Close)

	f := NewCelesTrakFetcher(server.Client())
	f.MinDownloadInterval = CelesTrakUpdateInterval
	now := time.Now()
	f.now = func() time.Time { return now }

	for _, step := range []struct {
		advance  time.Duration
		down     bool
		full     bool
		requests int
		reused   bool
		age      time.Duration // of FetchedAt
	}{
		{down: true, requests: 1},
		{requests: 2}, // a failure is not reused
		{advance: time.Hour, requests: 2, reused: true, age: time.Hour},
		{full: true, requests: 2, reused: true, age: time.Hour},
		{advance: time.Hour, requests: 3}, // due again, answered with 304
		{advance: time.Hour, requests: 3, reused: true, age: time.Hour},
		{advance: time.Hour, down: true, requests: 4},
		{down: true, requests: 5}, // a failure does not renew the body
	} {
		now = now.Add(step.advance)
		down = step.down
		fetch := f.Fetch
		if step.full {
			fetch = f.FetchFull
		}
		got, err := fetch(context.Background(), server.URL)
		if requests != step.requests || (err != nil) != step.down {
			t.Fatalf("step %+v: requests %d, err %v", step, requests, err)
		}
		if err != nil {
			continue
		}
		if got.SatelliteCount != 1 || got.Reused != step.reused || now.Sub(got.FetchedAt) != step.age ||
			step.reused && (got.NotModified || got.ETag != `"v1"`) {
			t.Fatalf("step %+v: got %+v, aged %s", step, got, now.Sub(got.FetchedAt))
		}
	}
}

func TestGPCacheConfirm(t *testing.T) {
	var c gpCache
	at := time.Now()
	c.put("u", gpCacheEntry{etag: `"v2"`})
	c.confirm("u", gpCacheEntry{etag: `"v1"`}, at) // a slow 304 to the older body
	if got := c.get("u"); got.etag != `"v2"` || !got.confirmed.IsZero() {
		t.Fatalf("a newer body was touched: %+v", got)
	}
	c.confirm("u", gpCacheEntry{etag: `"v2"`}, at)
	if got := c.get("u"); !got.confirmed.Equal(at) {
		t.Fatalf("not confirmed: %+v", got)
	}
}
