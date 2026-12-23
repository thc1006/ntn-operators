/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package metrics

import (
	"strconv"
	"testing"
)

func TestClientPool_IsBounded(t *testing.T) {
	p := NewClientPool()
	for i := range maxPooledClients + 10 {
		if _, err := p.Get("http://prometheus-" + strconv.Itoa(i) + ".example"); err != nil {
			t.Fatal(err)
		}
	}
	if len(p.clients) != maxPooledClients {
		t.Fatalf("pool holds %d clients, want %d", len(p.clients), maxPooledClients)
	}
}
