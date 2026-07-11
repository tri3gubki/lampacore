// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

// Package tmdb is a small cached client for the TMDB v3 API (api.themoviedb.org).
// Foundation for SERVER-SIDE aggregation (home feed, full cards): instead of the
// frontend firing dozens of TMDB requests, PalinkaCore fetches them here, caches
// (in-memory, per-URL TTL), and hands assembled data to the thin client.
//
// The API key is read from env PALINKACORE_TMDB_API_KEY (kept out of git). Generic
// Fetch returns raw JSON; callers (home.go, card.go) build the specific queries
// (discover/details/find/search) and shape the response.
package tmdb

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

// baseURL is a var so tests can point it at an httptest server.
var baseURL = "https://api.themoviedb.org/3"

var httpClient = &http.Client{Timeout: 12 * time.Second}

const maxBodyBytes = 4 << 20 // 4 MiB — discover/details responses are small

type cacheEntry struct {
	data json.RawMessage
	exp  time.Time
}

// Client is a cached TMDB fetcher. Safe for concurrent use.
type Client struct {
	key   string
	mu    sync.Mutex
	cache map[string]cacheEntry
}

// New builds a client. Empty key → Configured() is false and Fetch errors.
func New(key string) *Client {
	return &Client{key: strings.TrimSpace(key), cache: map[string]cacheEntry{}}
}

// Configured reports whether an API key is set.
func (c *Client) Configured() bool { return c.key != "" }

// Fetch does a cached GET of a TMDB path (e.g. "discover/movie") with query
// params q. api_key is added automatically. ttl>0 caches the response by the
// request (excluding api_key) for that duration; ttl==0 skips the cache.
func (c *Client) Fetch(ctx context.Context, path string, q url.Values, ttl time.Duration) (json.RawMessage, error) {
	if c.key == "" {
		return nil, fmt.Errorf("tmdb: no api key")
	}
	if q == nil {
		q = url.Values{}
	}

	ck := cacheKey(path, q)

	if ttl > 0 {
		c.mu.Lock()
		if e, ok := c.cache[ck]; ok && time.Now().Before(e.exp) {
			data := e.data
			c.mu.Unlock()
			return data, nil
		}
		c.mu.Unlock()
	}

	// api_key only on the wire, never in the cache key.
	wire := url.Values{}
	for k, v := range q {
		wire[k] = v
	}
	wire.Set("api_key", c.key)
	full := baseURL + "/" + strings.TrimPrefix(path, "/") + "?" + wire.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, full, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
		return nil, fmt.Errorf("tmdb: status %d for %s", resp.StatusCode, path)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return nil, err
	}
	data := json.RawMessage(body)

	if ttl > 0 {
		c.mu.Lock()
		c.cache[ck] = cacheEntry{data: data, exp: time.Now().Add(ttl)}
		c.mu.Unlock()
	}
	return data, nil
}

// cacheKey is a stable string for a request, EXCLUDING api_key (so a single key
// doesn't bloat the cache and the key never lands in memory keys).
func cacheKey(path string, q url.Values) string {
	keys := make([]string, 0, len(q))
	for k := range q {
		if k == "api_key" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var b strings.Builder
	b.WriteString(strings.TrimPrefix(path, "/"))
	b.WriteByte('?')
	for i, k := range keys {
		if i > 0 {
			b.WriteByte('&')
		}
		vals := append([]string(nil), q[k]...)
		sort.Strings(vals)
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(strings.Join(vals, ","))
	}
	return b.String()
}
