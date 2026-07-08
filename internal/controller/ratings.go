// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

// Ratings proxy — bolt-on metadata source. TMDB cards carry an imdb_id but no
// IMDb/Rotten-Tomatoes/Metacritic rating; the frontend fetches these by imdb_id
// to fill the card's rating slots. Does NOT touch TMDB-based card rendering.
//
// The OMDb API key comes from settings (entered in the Palinka UI) with env
// PALINKACORE_OMDB_API_KEY as fallback — see apikeys.go. No key → empty result,
// ratings just don't show. Misses (not found / errors) → empty {} as well.
//
//	GET /api/v1/ratings?imdb=tt1234567 → { "imdb": "8.5", "rt": "95%", ... } | {}
package controller

import (
	"context"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/tri3gubki/palinkacore/internal/metadata/omdb"
)

func (c *Controller) registerRatingsRoutes(r chi.Router) {
	r.Get("/api/v1/ratings", c.getRatings)
}

func (c *Controller) getRatings(w http.ResponseWriter, r *http.Request) {
	imdb := r.URL.Query().Get("imdb")
	key := c.omdbAPIKey()
	if imdb == "" || key == "" {
		writeJSON(w, map[string]any{})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 9*time.Second)
	defer cancel()

	ratings, ok := omdb.Get(ctx, imdb, key)
	if !ok {
		writeJSON(w, map[string]any{})
		return
	}
	writeJSON(w, ratings)
}
