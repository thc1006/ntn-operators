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
	var requests, status int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.Header.Get("If-None-Match") != "" {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		w.WriteHeader(status)
		_, _ = fmt.Fprint(w, body)
	}))
	t.Cleanup(server.Close)

	f := NewCelesTrakFetcher(server.Client())
	f.MinDownloadInterval = CelesTrakUpdateInterval
	now := time.Now()
	f.now = func() time.Time { return now }

	// A failure is not reused.
	status = http.StatusNotFound
	if _, err := f.Fetch(context.Background(), server.URL); err == nil {
		t.Fatal("want the 404")
	}
	status = http.StatusOK

	for _, step := range []struct {
		advance  time.Duration
		full     bool
		requests int
		age      time.Duration // of FetchedAt
	}{
		{0, false, 2, 0},
		{time.Hour, false, 2, time.Hour},
		{0, true, 2, time.Hour},
		{time.Hour, false, 3, 0},         // due again, answered with 304
		{time.Hour, false, 3, time.Hour}, // the 304 confirmed the body
	} {
		now = now.Add(step.advance)
		fetch := f.Fetch
		if step.full {
			fetch = f.FetchFull
		}
		got, err := fetch(context.Background(), server.URL)
		if err != nil || got.SatelliteCount != 1 || requests != step.requests || now.Sub(got.FetchedAt) != step.age {
			t.Fatalf("step %+v: requests %d, result %d sets aged %s, err %v",
				step, requests, got.SatelliteCount, now.Sub(got.FetchedAt), err)
		}
	}
}
