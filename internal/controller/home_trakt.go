// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

// home_trakt.go — Trakt-сигналы для умных полок Главной: trending/watched/
// collected-списки (лучший сигнал «популярно И доступно» — люди коллекционируют
// то, что скачали). Trakt отдаёт только id → маппим tmdb-id на полные
// TMDB-карточки (постеры/языки/оценки), чтобы лента выглядела однородно.
// Client ID — из настроек (вводится в UI) с env-фолбэком, см. apikeys.go
// (публичные чтения, без OAuth). Пусто → лента строится без Trakt (graceful).
package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"time"
)

const (
	traktBase     = "https://api.trakt.tv"
	traktListSize = 30 // сколько тянуть из каждого списка (movies/shows) до маппинга на TMDB
)

var traktHTTP = &http.Client{Timeout: 12 * time.Second}

type traktRef struct {
	tmdbID int
	media  string // "movie" | "tv"
}

// fetchTraktRefs тянет один Trakt-список (collected/weekly) и достаёт tmdb-id
// в порядке убывания «коллекционеров». media — что проставить карточкам.
func (c *Controller) fetchTraktRefs(ctx context.Context, path, media string) []traktRef {
	id := c.traktClientID()
	if id == "" {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, traktBase+path+"?limit="+strconv.Itoa(traktListSize), nil)
	if err != nil {
		return nil
	}
	req.Header.Set("trakt-api-key", id)
	req.Header.Set("trakt-api-version", "2")
	req.Header.Set("Content-Type", "application/json")
	resp, err := traktHTTP.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	var rows []map[string]json.RawMessage
	if json.NewDecoder(resp.Body).Decode(&rows) != nil {
		return nil
	}
	out := make([]traktRef, 0, len(rows))
	for _, row := range rows {
		// строка несёт "movie" ИЛИ "show" с ids.tmdb
		for _, key := range []string{"movie", "show"} {
			ent, ok := row[key]
			if !ok {
				continue
			}
			var e struct {
				IDs struct {
					TMDB int `json:"tmdb"`
				} `json:"ids"`
			}
			if json.Unmarshal(ent, &e) == nil && e.IDs.TMDB > 0 {
				out = append(out, traktRef{tmdbID: e.IDs.TMDB, media: media})
			}
		}
	}
	return out
}
