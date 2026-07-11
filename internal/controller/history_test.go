// SPDX-FileCopyrightText: 2026 TorrPlay
// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func doPut(t *testing.T, router http.Handler, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPut, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	return rr
}

func TestHistoryPutGetRoundTrip(t *testing.T) {
	ctrl, cleanup := newTestController(t)
	defer cleanup()

	val := `{"balanser_name":"Torrent","season":2,"episode":5}`
	rr := doPut(t, ctrl.router, "/api/v1/history/abc123", val)
	require.Equal(t, http.StatusNoContent, rr.Code)

	// Single GET returns the stored value verbatim.
	rr = doGet(t, ctrl.router, "/api/v1/history/abc123")
	require.Equal(t, http.StatusOK, rr.Code)
	assert.JSONEq(t, val, rr.Body.String())

	// Bulk GET includes the entry keyed by id.
	rr = doGet(t, ctrl.router, "/api/v1/history")
	require.Equal(t, http.StatusOK, rr.Code)
	var all map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &all))
	require.Contains(t, all, "abc123")
	assert.JSONEq(t, val, string(all["abc123"]))
}

func TestHistoryOverwrite(t *testing.T) {
	ctrl, cleanup := newTestController(t)
	defer cleanup()

	require.Equal(t, http.StatusNoContent, doPut(t, ctrl.router, "/api/v1/history/k", `{"episode":1}`).Code)
	require.Equal(t, http.StatusNoContent, doPut(t, ctrl.router, "/api/v1/history/k", `{"episode":9}`).Code)

	rr := doGet(t, ctrl.router, "/api/v1/history/k")
	assert.JSONEq(t, `{"episode":9}`, rr.Body.String())
}

func TestHistoryGetMissing(t *testing.T) {
	ctrl, cleanup := newTestController(t)
	defer cleanup()

	rr := doGet(t, ctrl.router, "/api/v1/history/nope")
	assert.Equal(t, http.StatusNotFound, rr.Code)
}

func TestHistoryPutRejectsInvalidJSON(t *testing.T) {
	ctrl, cleanup := newTestController(t)
	defer cleanup()

	rr := doPut(t, ctrl.router, "/api/v1/history/k", `not json`)
	assert.Equal(t, http.StatusBadRequest, rr.Code)
}

func TestHistoryEmptyInitially(t *testing.T) {
	ctrl, cleanup := newTestController(t)
	defer cleanup()

	rr := doGet(t, ctrl.router, "/api/v1/history")
	require.Equal(t, http.StatusOK, rr.Code)
	assert.JSONEq(t, `{}`, rr.Body.String())
}
