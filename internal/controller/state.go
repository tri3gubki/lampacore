// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

// Cross-device client-state store (P4). Palinka's continue-watching positions
// (timeline / file_view) and favorites/bookmarks were localStorage-only; routing
// them through here makes them shared across every device on the LAN.
//
// A thin opaque key→JSON store, SEPARATE from /api/v1/history so it never
// pollutes the per-title history hydration. The server does not interpret the
// value. The client merges (union for favorites, furthest progress per item for
// timeline) on hydrate, backs up local data before the first merge, and falls
// back to pure-local when the server is unreachable. Plain chi routes (not
// OpenAPI-validated).
//
//	GET    /api/v1/state        → { "<key>": <value>, ... }   (bulk, for hydration)
//	GET    /api/v1/state/{key}  → <value>                     (single)
//	PUT    /api/v1/state/{key}  → store request body as the value
package controller

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/tri3gubki/palinkacore/internal/api"
	"github.com/tri3gubki/palinkacore/internal/database"
)

// maxStateValueBytes is generous: the favorites blob carries a full card object
// per bookmarked title, and the timeline blob one entry per watched episode.
const maxStateValueBytes = 4 * 1024 * 1024

func (c *Controller) registerStateRoutes(r chi.Router) {
	r.Get("/api/v1/state", c.getState)
	r.Get("/api/v1/state/{key}", c.getStateEntry)
	r.Put("/api/v1/state/{key}", c.putStateEntry)
}

func (c *Controller) getState(w http.ResponseWriter, _ *http.Request) {
	entries, err := c.db.GetState()
	if err != nil {
		api.HTTPError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if entries == nil {
		entries = map[string]json.RawMessage{}
	}
	writeJSON(w, entries)
}

func (c *Controller) getStateEntry(w http.ResponseWriter, r *http.Request) {
	key := chi.URLParam(r, "key")
	if key == "" {
		api.HTTPError(w, "missing key", http.StatusBadRequest)
		return
	}
	value, err := c.db.GetStateEntry(key)
	if err != nil {
		if errors.Is(err, database.ErrStateNotFound) {
			api.HTTPError(w, "not found", http.StatusNotFound)
			return
		}
		api.HTTPError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(value)
}

func (c *Controller) putStateEntry(w http.ResponseWriter, r *http.Request) {
	key := chi.URLParam(r, "key")
	if key == "" {
		api.HTTPError(w, "missing key", http.StatusBadRequest)
		return
	}

	defer r.Body.Close()
	body, err := io.ReadAll(io.LimitReader(r.Body, maxStateValueBytes))
	if err != nil {
		api.HTTPError(w, "failed to read body", http.StatusBadRequest)
		return
	}
	if !json.Valid(body) {
		api.HTTPError(w, "body must be valid JSON", http.StatusBadRequest)
		return
	}

	if err := c.db.SetStateEntry(key, body); err != nil {
		api.HTTPError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
