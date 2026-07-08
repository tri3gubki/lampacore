// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

// Server-side downloads metadata store. The Palinka "Downloads" UI shows TMDB
// artwork (poster / title / season / episode context) for each torrent. That
// metadata used to live only in the browser's localStorage on the device that
// started the download, so a TV (or any freshly-opened device) had no artwork
// and fell back to fragile release-name auto-detection.
//
// Routing it through here makes it shared across every device on the LAN, keyed
// by infohash. It is a thin opaque key→JSON store: the server does not interpret
// the value. DeleteTorrent cascades the entry (see database.BBoltDB).
//
//	GET    /api/v1/downloads/meta          → { "<infohash>": <meta>, ... }  (bulk)
//	PUT    /api/v1/downloads/meta/{hash}   → store request body as the value
package controller

import (
	"encoding/json"
	"io"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/tri3gubki/palinkacore/internal/api"
)

// maxDownloadsMetaBytes caps a single meta entry. Entries are small TMDB JSON
// objects (ids, paths, titles); 16 KiB is generous and bounds abuse.
const maxDownloadsMetaBytes = 16 * 1024

func (c *Controller) registerDownloadsMetaRoutes(r chi.Router) {
	r.Get("/api/v1/downloads/meta", c.getDownloadsMeta)
	r.Put("/api/v1/downloads/meta/{hash}", c.putDownloadsMeta)
	r.Delete("/api/v1/downloads/meta/{hash}", c.deleteDownloadsMeta)
}

func (c *Controller) getDownloadsMeta(w http.ResponseWriter, _ *http.Request) {
	entries, err := c.db.GetDownloadsMeta()
	if err != nil {
		api.HTTPError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if entries == nil {
		entries = map[string]json.RawMessage{}
	}
	writeJSON(w, entries)
}

func (c *Controller) putDownloadsMeta(w http.ResponseWriter, r *http.Request) {
	// Validate + normalise the infohash (lower-case hex) so lookups are
	// case-insensitive and only well-formed keys land in the store.
	ih, ok := parseInfoHash(chi.URLParam(r, "hash"))
	if !ok {
		api.HTTPError(w, "invalid infohash", http.StatusBadRequest)
		return
	}

	defer r.Body.Close()
	body, err := io.ReadAll(io.LimitReader(r.Body, maxDownloadsMetaBytes))
	if err != nil {
		api.HTTPError(w, "failed to read body", http.StatusBadRequest)
		return
	}
	if !json.Valid(body) {
		api.HTTPError(w, "body must be valid JSON", http.StatusBadRequest)
		return
	}

	if err := c.db.SetDownloadsMeta(ih.HexString(), body); err != nil {
		api.HTTPError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// deleteDownloadsMeta removes the meta entry for an infohash. Used to clean up
// when a torrent is deleted (otherwise meta leaks — stale entries for removed
// downloads). Idempotent: deleting a missing key is still 204.
func (c *Controller) deleteDownloadsMeta(w http.ResponseWriter, r *http.Request) {
	ih, ok := parseInfoHash(chi.URLParam(r, "hash"))
	if !ok {
		api.HTTPError(w, "invalid infohash", http.StatusBadRequest)
		return
	}
	if err := c.db.DeleteDownloadsMeta(ih.HexString()); err != nil {
		api.HTTPError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
