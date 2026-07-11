// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package controller

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidTMDBPath(t *testing.T) {
	valid := []string{
		"tv/1399/season/1", "movie/693134", "person/287", "search/multi",
		"discover/movie", "find/tt0944947", "collection/10", "configuration",
		"tv/1399", "trending/all/week",
	}
	for _, p := range valid {
		assert.True(t, validTMDBPath(p), "expected valid: %q", p)
	}
	invalid := []string{
		"", "/", "..", "tv/../movie", "tv/1/../../etc", // dots blocked
		"http://evil.com", "//evil", "account/123", "auth/token", // bad root / scheme
		"tv/1?api_key=x", "tv/1&x=1", "tv 1", "TV/1", // bad chars / non-whitelisted root
	}
	for _, p := range invalid {
		assert.False(t, validTMDBPath(p), "expected invalid: %q", p)
	}
}

func TestTMDBProxyRouting(t *testing.T) {
	ctrl, cleanup := newTestController(t)
	defer cleanup()

	// Invalid path → 400 (validated before the config check).
	assert.Equal(t, http.StatusBadRequest, doGet(t, ctrl.router, "/api/v1/tmdb?path=account/1").Code)
	assert.Equal(t, http.StatusBadRequest, doGet(t, ctrl.router, "/api/v1/tmdb?path=../etc").Code)
	assert.Equal(t, http.StatusBadRequest, doGet(t, ctrl.router, "/api/v1/tmdb").Code) // no path

	// Valid path but no TMDB key configured in tests → 503 (route is wired, not 404).
	rr := doGet(t, ctrl.router, "/api/v1/tmdb?path=tv/1399/season/1&language=ru-RU")
	require.NotEqual(t, http.StatusNotFound, rr.Code, "route must be registered")
	assert.Equal(t, http.StatusServiceUnavailable, rr.Code)
}
