// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

// Cached TMDB read proxy (P5). The thin client routes its REMAINING direct TMDB
// reads (season episodes tv/{id}/season/{n}, search-by-name, persons, …) through
// here instead of hitting api.themoviedb.org itself. Benefit (the key is a shared
// PUBLIC key, so this is NOT about hiding it): one in-memory cache shared by every
// device on the LAN → fewer hits on the public key (less throttling), faster cold
// opens, thinner client. Reuses the same cached client as the home/card endpoints.
//
//	GET /api/v1/tmdb?path=tv/1399/season/1&language=ru-RU → raw TMDB JSON (cached)
//
// SSRF / path-injection guard: `path` must match a safe charset AND its first
// segment must be a whitelisted TMDB resource; api_key is never accepted from the
// client (the server adds its own). Absent/invalid → 4xx and the client falls back
// to a direct TMDB request. Plain chi route (not OpenAPI-validated).
package controller

import (
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/tri3gubki/palinkacore/internal/api"
)

// tmdbProxyTTL — TMDB read data (episodes/persons/search) is stable enough; a few
// hours of shared cache cuts public-key hits hard without going stale in practice.
const tmdbProxyTTL = 6 * time.Hour

var (
	// Safe path: letters/digits/_/-/ and slashes, no dots (blocks "..") , no leading slash.
	reTMDBPath = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_/-]*$`)
	// Whitelisted first path segments (TMDB read resources the client legitimately needs).
	tmdbAllowedRoots = map[string]bool{
		"tv": true, "movie": true, "person": true, "search": true, "discover": true,
		"find": true, "collection": true, "genre": true, "configuration": true,
		"trending": true, "keyword": true, "network": true, "company": true, "credit": true,
	}
)

func validTMDBPath(p string) bool {
	if p == "" || len(p) > 200 || !reTMDBPath.MatchString(p) {
		return false
	}
	root := p
	if i := strings.IndexByte(p, '/'); i >= 0 {
		root = p[:i]
	}
	return tmdbAllowedRoots[root]
}

func (c *Controller) registerTMDBProxyRoutes(r chi.Router) {
	r.Get("/api/v1/tmdb", c.tmdbProxy)
}

func (c *Controller) tmdbProxy(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	path := strings.TrimPrefix(q.Get("path"), "/")
	if !validTMDBPath(path) {
		api.HTTPError(w, "invalid tmdb path", http.StatusBadRequest)
		return
	}

	cl := getHomeTMDB()
	if !cl.Configured() {
		api.HTTPError(w, "tmdb not configured", http.StatusServiceUnavailable)
		return
	}

	// Forward all params except path/api_key (the server supplies its own key).
	fwd := url.Values{}
	for k, v := range q {
		if k == "path" || k == "api_key" {
			continue
		}
		fwd[k] = v
	}

	raw, err := cl.Fetch(r.Context(), path, fwd, tmdbProxyTTL)
	if err != nil {
		api.HTTPError(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(raw)
}
