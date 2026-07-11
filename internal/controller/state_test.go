// SPDX-FileCopyrightText: 2026 TorrPlay
// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package controller

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStatePutGetRoundTrip(t *testing.T) {
	ctrl, cleanup := newTestController(t)
	defer cleanup()

	val := `{"card":[{"id":1}],"like":[1],"history":[1]}`
	require.Equal(t, http.StatusNoContent, doPut(t, ctrl.router, "/api/v1/state/favorite", val).Code)

	// Single GET returns the stored blob verbatim.
	rr := doGet(t, ctrl.router, "/api/v1/state/favorite")
	require.Equal(t, http.StatusOK, rr.Code)
	assert.JSONEq(t, val, rr.Body.String())

	// Bulk GET includes the entry keyed by name.
	rr = doGet(t, ctrl.router, "/api/v1/state")
	require.Equal(t, http.StatusOK, rr.Code)
	var all map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &all))
	require.Contains(t, all, "favorite")
}

func TestStateOverwriteAndIsolation(t *testing.T) {
	ctrl, cleanup := newTestController(t)
	defer cleanup()

	require.Equal(t, http.StatusNoContent, doPut(t, ctrl.router, "/api/v1/state/timeline", `{"h1":{"percent":10}}`).Code)
	require.Equal(t, http.StatusNoContent, doPut(t, ctrl.router, "/api/v1/state/timeline", `{"h1":{"percent":90}}`).Code)

	rr := doGet(t, ctrl.router, "/api/v1/state/timeline")
	require.Equal(t, http.StatusOK, rr.Code)
	assert.JSONEq(t, `{"h1":{"percent":90}}`, rr.Body.String())

	// State must NOT leak into the history store (separate bucket).
	rr = doGet(t, ctrl.router, "/api/v1/history")
	require.Equal(t, http.StatusOK, rr.Code)
	var hist map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &hist))
	assert.NotContains(t, hist, "timeline")
	assert.NotContains(t, hist, "favorite")
}

func TestStateBadJSON(t *testing.T) {
	ctrl, cleanup := newTestController(t)
	defer cleanup()
	require.Equal(t, http.StatusBadRequest, doPut(t, ctrl.router, "/api/v1/state/favorite", `not json`).Code)
}

func TestStateMissingEntry(t *testing.T) {
	ctrl, cleanup := newTestController(t)
	defer cleanup()
	require.Equal(t, http.StatusNotFound, doGet(t, ctrl.router, "/api/v1/state/nope").Code)
}
