// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package tmdb

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"
)

func TestFetchAddsKeyAndCaches(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		if got := r.URL.Query().Get("api_key"); got != "KEY" {
			t.Errorf("api_key not added: got %q", got)
		}
		if got := r.URL.Query().Get("language"); got != "ru-RU" {
			t.Errorf("language passthrough: got %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"results":[{"id":1}]}`))
	}))
	defer srv.Close()

	old := baseURL
	baseURL = srv.URL
	defer func() { baseURL = old }()

	c := New("KEY")
	if !c.Configured() {
		t.Fatal("Configured() false with key set")
	}

	q := url.Values{}
	q.Set("language", "ru-RU")
	q.Set("region", "US")

	// First call → network.
	b1, err := c.Fetch(context.Background(), "discover/movie", q, time.Minute)
	if err != nil {
		t.Fatalf("fetch1: %v", err)
	}
	if string(b1) != `{"results":[{"id":1}]}` {
		t.Fatalf("body1: %s", b1)
	}

	// Second identical call → cache (no new hit).
	q2 := url.Values{}
	q2.Set("region", "US")
	q2.Set("language", "ru-RU")
	if _, err := c.Fetch(context.Background(), "discover/movie", q2, time.Minute); err != nil {
		t.Fatalf("fetch2: %v", err)
	}
	if n := atomic.LoadInt32(&hits); n != 1 {
		t.Fatalf("expected 1 network hit (cache), got %d", n)
	}

	// ttl=0 → bypass cache (new hit).
	if _, err := c.Fetch(context.Background(), "discover/movie", q, 0); err != nil {
		t.Fatalf("fetch3: %v", err)
	}
	if n := atomic.LoadInt32(&hits); n != 2 {
		t.Fatalf("expected 2 hits (ttl=0 bypass), got %d", n)
	}
}

func TestFetchNoKey(t *testing.T) {
	c := New("")
	if c.Configured() {
		t.Fatal("Configured() true with empty key")
	}
	if _, err := c.Fetch(context.Background(), "discover/movie", nil, 0); err == nil {
		t.Fatal("expected error with no key")
	}
}

func TestFetchNon200(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"status_message":"invalid key"}`))
	}))
	defer srv.Close()
	old := baseURL
	baseURL = srv.URL
	defer func() { baseURL = old }()

	c := New("KEY")
	if _, err := c.Fetch(context.Background(), "discover/movie", nil, 0); err == nil {
		t.Fatal("expected error on non-200")
	}
}

func TestCacheKeyStableRegardlessOfOrderAndKey(t *testing.T) {
	a := url.Values{}
	a.Set("region", "US")
	a.Set("language", "ru-RU")
	a.Set("api_key", "SECRET")

	b := url.Values{}
	b.Set("language", "ru-RU")
	b.Set("region", "US")

	if cacheKey("discover/movie", a) != cacheKey("discover/movie", b) {
		t.Fatal("cacheKey must ignore api_key and param order")
	}
}
