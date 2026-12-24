package ephemeris

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestFetchers_ReportTheHTTPStatus(t *testing.T) {
	spaceTrack := func(login, query int) (GPFetcher, string) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == loginPath {
				w.WriteHeader(login)
				_, _ = fmt.Fprint(w, `""`)
				return
			}
			w.WriteHeader(query)
		}))
		t.Cleanup(server.Close)
		f := NewSpaceTrackFetcher(server.Client(), server.URL)
		f.SetCredentials("u", "p")
		return f, server.URL + "/gp"
	}
	celesTrak := func(code int) (GPFetcher, string) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(code)
		}))
		t.Cleanup(server.Close)
		return NewCelesTrakFetcher(server.Client()), server.URL
	}

	for _, c := range []struct {
		name string
		make func() (GPFetcher, string)
		want int
	}{
		{"CelesTrak 404", func() (GPFetcher, string) { return celesTrak(404) }, 404},
		{"CelesTrak 503", func() (GPFetcher, string) { return celesTrak(503) }, 503},
		{"Space-Track login 503", func() (GPFetcher, string) { return spaceTrack(503, 200) }, 503},
		{"Space-Track query 404", func() (GPFetcher, string) { return spaceTrack(200, 404) }, 404},
		{"Space-Track query 500", func() (GPFetcher, string) { return spaceTrack(200, 500) }, 500},
		{"Space-Track 401 after a fresh login", func() (GPFetcher, string) { return spaceTrack(200, 401) }, 401},
	} {
		fetcher, url := c.make()
		_, err := fetcher.Fetch(context.Background(), url)
		status, ok := errors.AsType[*HTTPStatusError](err)
		if !ok || status.StatusCode != c.want || !errors.Is(err, ErrBadResponse) {
			t.Errorf("%s: got %v, want an HTTPStatusError with %d", c.name, err, c.want)
		}
	}

	// A login 4xx stays a transient error, and a rate limit at login is one.
	f, url := spaceTrack(404, 200)
	_, err := f.Fetch(context.Background(), url)
	if _, ok := errors.AsType[*HTTPStatusError](err); ok || err == nil {
		t.Errorf("login 404: got %v", err)
	}
	f, url = spaceTrack(429, 200)
	if _, err = f.Fetch(context.Background(), url); !errors.Is(err, ErrRateLimited) {
		t.Errorf("login 429: got %v", err)
	}
}
