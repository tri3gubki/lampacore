// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

// Server-side watched-history store (M6). Palinka's per-title "last watched"
// widget (balanser/voice/season/episode) was localStorage-only; routing it
// through here makes it shared across every device on the LAN.
//
// It is a thin opaque key→JSON store: the key is Palinka's file_id (a hash of the
// title) and the value is whatever JSON the client writes. The server does not
// interpret the value. Registered as plain chi routes (not OpenAPI-validated).
//
//	GET    /api/v1/history        → { "<id>": <value>, ... }   (bulk, for hydration)
//	GET    /api/v1/history/{id}   → <value>                    (single)
//	PUT    /api/v1/history/{id}   → store request body as the value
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

const maxHistoryValueBytes = 64 * 1024 // generous; entries are tiny JSON objects

func (c *Controller) registerHistoryRoutes(r chi.Router) {
	r.Get("/api/v1/history", c.getHistory)
	r.Get("/api/v1/history/{id}", c.getHistoryEntry)
	r.Put("/api/v1/history/{id}", c.putHistoryEntry)
}

func (c *Controller) getHistory(w http.ResponseWriter, _ *http.Request) {
	entries, err := c.db.GetHistory()
	if err != nil {
		api.HTTPError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if entries == nil {
		entries = map[string]json.RawMessage{}
	}
	writeJSON(w, entries)
}

func (c *Controller) getHistoryEntry(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if id == "" {
		api.HTTPError(w, "missing id", http.StatusBadRequest)
		return
	}
	value, err := c.db.GetHistoryEntry(id)
	if err != nil {
		if errors.Is(err, database.ErrHistoryNotFound) {
			api.HTTPError(w, "not found", http.StatusNotFound)
			return
		}
		api.HTTPError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(value)
}

func (c *Controller) putHistoryEntry(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if id == "" {
		api.HTTPError(w, "missing id", http.StatusBadRequest)
		return
	}

	defer r.Body.Close()
	body, err := io.ReadAll(io.LimitReader(r.Body, maxHistoryValueBytes))
	if err != nil {
		api.HTTPError(w, "failed to read body", http.StatusBadRequest)
		return
	}
	if !json.Valid(body) {
		api.HTTPError(w, "body must be valid JSON", http.StatusBadRequest)
		return
	}

	if err := c.db.SetHistoryEntry(id, body); err != nil {
		api.HTTPError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
