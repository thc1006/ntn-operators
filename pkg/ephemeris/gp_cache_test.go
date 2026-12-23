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
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/akhenakh/sgp4"
)

func TestGPCache_DropsLeastRecentlyUsed(t *testing.T) {
	var c gpCache
	for i := range maxCachedURLs {
		c.put(strconv.Itoa(i), gpCacheEntry{etag: "e"})
	}
	c.get("0") // now the most recently used
	c.put("new", gpCacheEntry{etag: "e"})

	if len(c.entries) != maxCachedURLs {
		t.Fatalf("entries = %d, want %d", len(c.entries), maxCachedURLs)
	}
	if c.get("0").etag == "" || c.get("1").etag != "" {
		t.Fatal("the URL used least recently should be the one dropped")
	}
}

func TestGPCache_BoundsElementSets(t *testing.T) {
	var c gpCache
	full := make([]sgp4.OMM, maxCachedElementSets/2)
	for _, url := range []string{"a", "b", "c"} {
		c.put(url, gpCacheEntry{etag: url, omms: full})
	}
	if c.get("a").etag != "" || c.get("b").etag == "" || c.get("c").etag == "" {
		t.Fatalf("want only the two newest bodies, got %d entries", len(c.entries))
	}
}

// Restored validators hold no element sets, so dropping one would free nothing.
func TestGPCache_KeepsValidatorsWhenOverElementSets(t *testing.T) {
	var c gpCache
	c.seed("restored", "e", "")
	c.put("a", gpCacheEntry{omms: make([]sgp4.OMM, maxCachedElementSets)})
	c.put("b", gpCacheEntry{omms: make([]sgp4.OMM, 1)})
	if c.get("restored").etag == "" || c.get("a").omms != nil {
		t.Fatal("want the full entry dropped and the restored validator kept")
	}
}

func TestCelesTrakFetcher_ValidatorsFollowTheBody(t *testing.T) {
	var sent []string
	replies := []struct {
		status int
		etag   string
	}{{http.StatusOK, `"a"`}, {http.StatusNotModified, ""}, {http.StatusOK, ""}, {http.StatusOK, ""}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reply := replies[len(sent)]
		sent = append(sent, r.Header.Get("If-None-Match"))
		if reply.etag != "" {
			w.Header().Set("ETag", reply.etag)
		}
		w.WriteHeader(reply.status)
		if reply.status == http.StatusOK {
			_, _ = w.Write([]byte(sampleOMMJSON))
		}
	}))
	defer server.Close()

	fetcher := NewCelesTrakFetcher(server.Client())
	sizes := make([]int, 0, len(replies))
	for range replies {
		res, err := fetcher.Fetch(context.Background(), server.URL)
		if err != nil {
			t.Fatal(err)
		}
		sizes = append(sizes, len(res.OMMs))
	}
	if sizes[0] == 0 || sizes[1] != sizes[0] {
		t.Errorf("element sets = %v, want the 304 to repeat the body", sizes)
	}
	// The third reply had no ETag, so the fourth request must not send the old one.
	if want := []string{"", `"a"`, `"a"`, ""}; !slices.Equal(sent, want) {
		t.Errorf("If-None-Match = %q, want %q", sent, want)
	}
}

func TestCelesTrakFetcher_DropsLongValidators(t *testing.T) {
	var sent []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent = append(sent, r.Header.Get("If-None-Match"))
		w.Header().Set("ETag", `"`+strings.Repeat("a", 2048)+`"`)
		_, _ = w.Write([]byte(sampleOMMJSON))
	}))
	defer server.Close()

	fetcher := NewCelesTrakFetcher(server.Client())
	for range 2 {
		res, err := fetcher.Fetch(context.Background(), server.URL)
		if err != nil {
			t.Fatal(err)
		}
		if res.ETag != "" {
			t.Errorf("ETag of %d bytes surfaced, want none", len(res.ETag))
		}
	}
	if sent[1] != "" {
		t.Errorf("sent an If-None-Match of %d bytes, want none", len(sent[1]))
	}
}
