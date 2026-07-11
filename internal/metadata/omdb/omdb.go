// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

// Package omdb fetches aggregate ratings (IMDb / Rotten Tomatoes / Metacritic)
// for a title by IMDb id from the OMDb API (omdbapi.com). Bolt-on metadata
// source: TMDB cards carry an imdb_id but no IMDb/RT rating, so the frontend
// fills those slots from here. Does NOT touch TMDB-based card rendering.
//
// OMDb requires a free API key (1000 req/day). Results are cached in-memory
// (24h) — ratings change slowly, and the cache keeps us well under the quota.
package omdb

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// baseURL is a var so tests can point it at an httptest server.
var baseURL = "https://www.omdbapi.com/"

var httpClient = &http.Client{Timeout: 8 * time.Second}

const cacheTTL = 24 * time.Hour

// Ratings is the trimmed rating set the frontend shows.
type Ratings struct {
	IMDb       string `json:"imdb"`       // "8.5"
	IMDbVotes  string `json:"imdb_votes"` // "1,234,567"
	RT         string `json:"rt"`         // "95%"
	Metacritic string `json:"metacritic"` // "78"
}

type cacheEntry struct {
	r   Ratings
	ok  bool
	exp time.Time
}

var (
	cacheMu sync.Mutex
	cache   = map[string]cacheEntry{}
)

// Get returns ratings for an IMDb id. ok=false on missing key/id, network or
// parse failure, or "not found" — caller treats that as "no ratings" (the card
// just keeps its TMDB rating). Best-effort, never blocks rendering.
func Get(ctx context.Context, imdbID, apiKey string) (Ratings, bool) {
	imdbID = strings.TrimSpace(imdbID)
	if imdbID == "" || apiKey == "" {
		return Ratings{}, false
	}

	cacheMu.Lock()
	if e, found := cache[imdbID]; found && time.Now().Before(e.exp) {
		cacheMu.Unlock()
		return e.r, e.ok
	}
	cacheMu.Unlock()

	r, ok := fetch(ctx, imdbID, apiKey)

	cacheMu.Lock()
	cache[imdbID] = cacheEntry{r: r, ok: ok, exp: time.Now().Add(cacheTTL)}
	cacheMu.Unlock()
	return r, ok
}

func fetch(ctx context.Context, imdbID, apiKey string) (Ratings, bool) {
	q := url.Values{}
	q.Set("apikey", apiKey)
	q.Set("i", imdbID)
	q.Set("tomatoes", "true")

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"?"+q.Encode(), nil)
	if err != nil {
		return Ratings{}, false
	}
	req.Header.Set("Accept", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return Ratings{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Ratings{}, false
	}

	var parsed struct {
		Response   string `json:"Response"`
		IMDbRating string `json:"imdbRating"`
		IMDbVotes  string `json:"imdbVotes"`
		Metascore  string `json:"Metascore"`
		Ratings    []struct {
			Source string `json:"Source"`
			Value  string `json:"Value"`
		} `json:"Ratings"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 128*1024)).Decode(&parsed); err != nil {
		return Ratings{}, false
	}
	if !strings.EqualFold(parsed.Response, "True") {
		return Ratings{}, false // OMDb "Response":"False" (not found / bad key)
	}

	out := Ratings{}
	if v := clean(parsed.IMDbRating); v != "" {
		out.IMDb = v
	}
	if v := clean(parsed.IMDbVotes); v != "" {
		out.IMDbVotes = v
	}
	if v := clean(parsed.Metascore); v != "" {
		out.Metacritic = v
	}
	for _, r := range parsed.Ratings {
		if strings.EqualFold(r.Source, "Rotten Tomatoes") {
			out.RT = clean(r.Value)
		}
	}

	// Пусто (все поля N/A) — считаем «нет рейтингов».
	if out.IMDb == "" && out.RT == "" && out.Metacritic == "" {
		return Ratings{}, false
	}
	return out, true
}

// clean drops OMDb's "N/A" placeholder.
func clean(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || strings.EqualFold(s, "N/A") {
		return ""
	}
	return s
}

// VerifyKey checks an API key with a minimal request, bypassing the ratings
// cache (a cached miss must not mask a newly-entered valid key). Returns ok
// and a short machine reason: "" (ok), "invalid_key", "http_<code>", "network".
// Used by the settings "verify" button — the caller turns the reason into a
// user-facing message.
func VerifyKey(ctx context.Context, apiKey string) (bool, string) {
	q := url.Values{}
	q.Set("apikey", apiKey)
	q.Set("i", "tt0111161") // любой заведомо существующий тайтл

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"?"+q.Encode(), nil)
	if err != nil {
		return false, "network"
	}
	req.Header.Set("Accept", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return false, "network"
	}
	defer resp.Body.Close()

	// OMDb отвечает 401 + {"Response":"False","Error":"Invalid API key!"}.
	if resp.StatusCode == http.StatusUnauthorized {
		return false, "invalid_key"
	}
	if resp.StatusCode != http.StatusOK {
		return false, "http_" + strconv.Itoa(resp.StatusCode)
	}

	var parsed struct {
		Response string `json:"Response"`
		Error    string `json:"Error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&parsed); err != nil {
		return false, "network"
	}
	if strings.EqualFold(parsed.Response, "True") {
		return true, ""
	}
	if strings.Contains(strings.ToLower(parsed.Error), "key") {
		return false, "invalid_key"
	}
	return false, parsed.Error
}
