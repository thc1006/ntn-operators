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
	"sync"
	"time"

	"github.com/akhenakh/sgp4"
)

// The limits are generous on purpose: a URL that falls out is downloaded again in full,
// which CelesTrak may answer with 403 if the data has not changed.
const (
	maxCachedURLs        = 1024
	maxCachedElementSets = maxElementSets
)

// gpCacheEntry is the last body of a URL and the validators that came with it. A restored
// entry has validators only.
type gpCacheEntry struct {
	etag, lastModified string
	omms               []sgp4.OMM
	confirmed          time.Time // when the source last sent this body or a 304 for it
	used               uint64
}

// gpCache holds last bodies, for 304 replies and reuse. URLs come from CRs and change over
// time, so it drops the least recently used. The zero value is ready to use.
type gpCache struct {
	mu      sync.Mutex
	entries map[string]gpCacheEntry
	clock   uint64
}

func (c *gpCache) get(url string) gpCacheEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[url]
	if ok {
		c.store(url, e)
	}
	return e
}

func (c *gpCache) put(url string, e gpCacheEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.store(url, e)
}

// confirm dates a 304, unless a newer body replaced the one whose validators were sent.
func (c *gpCache) confirm(url string, sent gpCacheEntry, at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.entries[url]; ok && e.etag == sent.etag && e.lastModified == sent.lastModified {
		e.confirmed = at
		c.store(url, e)
	}
}

// seed adds restored validators without replacing ones learned from a live response.
func (c *gpCache) seed(url, etag, lastModified string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entries[url]
	if e.etag == "" {
		e.etag = etag
	}
	if e.lastModified == "" {
		e.lastModified = lastModified
	}
	c.store(url, e)
}

// store is called with mu held.
func (c *gpCache) store(url string, e gpCacheEntry) {
	if c.entries == nil {
		c.entries = map[string]gpCacheEntry{}
	}
	c.clock++
	e.used = c.clock
	c.entries[url] = e
	for {
		tooMany := len(c.entries) > maxCachedURLs
		sets, oldest := 0, ""
		for u, other := range c.entries {
			sets += len(other.omms)
			if u != url && (tooMany || len(other.omms) > 0) && (oldest == "" || other.used < c.entries[oldest].used) {
				oldest = u
			}
		}
		if oldest == "" || (len(c.entries) <= maxCachedURLs && sets <= maxCachedElementSets) {
			return
		}
		delete(c.entries, oldest)
	}
}
