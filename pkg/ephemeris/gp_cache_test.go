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
	"strconv"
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
	full := make([]sgp4.OMM, maxElementSets)
	for _, url := range []string{"a", "b", "c"} {
		c.put(url, gpCacheEntry{etag: url, omms: full})
	}
	if c.get("a").etag != "" || c.get("b").etag == "" || c.get("c").etag == "" {
		t.Fatalf("want only the two newest bodies, got %d entries", len(c.entries))
	}
}
