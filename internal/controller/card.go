// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

// card.go — серверная сборка карточки (P2 интеграции). GET /api/v1/card?id=&type=&lang=
// отдаёт {movie, persons, videos, collection} — точный контракт фронтового full()
// БЕЗ episodes (его фронт оставляет себе: countSeasons+seasonFix — гнильё, не портим).
// movie: details + append (external_ids/ratings/keywords/alt) + imdb_id + EN-fallback
// обзора. Кэш per (type:id:lang). Карточку фронт рендерит из этих полей как обычно.
package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	chi "github.com/go-chi/chi/v5"
	"github.com/tri3gubki/palinkacore/internal/api"
)

const cardTTL = 12 * time.Hour

type cardEntry struct {
	data cardResponse
	exp  time.Time
}

var (
	cardCacheMu sync.Mutex
	cardCache   = map[string]cardEntry{}
)

// sweepCardCacheLocked удаляет протухшие записи. Зовётся под cardCacheMu при
// каждой ВСТАВКЕ (вставка = промах кеша = уже был поход в TMDB на сотни мс,
// O(len) свип на этом фоне — шум): без свипа каждая уникальная комбинация
// type:id:lang жила в map навсегда — медленный рост памяти за недели аптайма.
func sweepCardCacheLocked(now time.Time) {
	for k, e := range cardCache {
		if now.After(e.exp) {
			delete(cardCache, k)
		}
	}
}

type cardResponse struct {
	Movie      map[string]any `json:"movie"`
	Persons    map[string]any `json:"persons,omitempty"`
	Videos     map[string]any `json:"videos,omitempty"`
	Collection map[string]any `json:"collection,omitempty"`
}

func (c *Controller) registerCardRoutes(r chi.Router) {
	r.Get("/api/v1/card", c.handleCard)
}

func (c *Controller) handleCard(w http.ResponseWriter, r *http.Request) {
	cl := getHomeTMDB()
	if !cl.Configured() {
		api.HTTPError(w, "tmdb api key not configured", http.StatusServiceUnavailable)
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	typ := strings.TrimSpace(r.URL.Query().Get("type"))
	lang := strings.TrimSpace(r.URL.Query().Get("lang"))
	if lang == "" {
		lang = defaultHomeLang
	}
	if id == "" || (typ != "movie" && typ != "tv") {
		api.HTTPError(w, "id and type=movie|tv required", http.StatusBadRequest)
		return
	}

	ck := typ + ":" + id + ":" + lang
	// Проверка свежести — под локом, одним атомом с чтением (e — копия
	// значения, наружу утекает уже проверенный снапшот).
	cardCacheMu.Lock()
	e, ok := cardCache[ck]
	fresh := ok && time.Now().Before(e.exp)
	cardCacheMu.Unlock()
	if fresh {
		writeJSON(w, e.data)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()

	out, err := c.buildCard(ctx, typ, id, lang)
	if err != nil || out.Movie == nil {
		// Пусто/ошибка — клиент сам уйдёт в фоллбэк (свой full()). Не кэшим.
		api.HTTPError(w, "card unavailable", http.StatusBadGateway)
		return
	}

	cardCacheMu.Lock()
	sweepCardCacheLocked(time.Now())
	cardCache[ck] = cardEntry{data: out, exp: time.Now().Add(cardTTL)}
	cardCacheMu.Unlock()
	writeJSON(w, out)
}

func (c *Controller) buildCard(ctx context.Context, typ, id, lang string) (cardResponse, error) {
	cl := getHomeTMDB()
	var out cardResponse

	// 1) details + append — обязательная часть (без неё карточки нет).
	dq := url.Values{}
	dq.Set("language", lang)
	dq.Set("append_to_response", "content_ratings,release_dates,external_ids,keywords,alternative_titles")
	raw, err := cl.Fetch(ctx, typ+"/"+id, dq, cardTTL)
	if err != nil {
		return out, err
	}
	var movie map[string]any
	if json.Unmarshal(raw, &movie) != nil || movie == nil {
		return out, err
	}
	movie["source"] = "tmdb"
	if ext, ok := movie["external_ids"].(map[string]any); ok {
		if imdb, ok := ext["imdb_id"].(string); ok && imdb != "" {
			movie["imdb_id"] = imdb
		}
	}

	// 2) persons (credits), videos (lang [+ en]) — параллельно.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		cq := url.Values{}
		cq.Set("language", lang)
		if b, e := cl.Fetch(ctx, typ+"/"+id+"/credits", cq, cardTTL); e == nil {
			var m map[string]any
			if json.Unmarshal(b, &m) == nil {
				out.Persons = m
			}
		}
	}()
	go func() {
		defer wg.Done()
		out.Videos = map[string]any{"results": c.cardVideos(ctx, typ, id, lang)}
	}()

	// 3) EN-fallback обзора, если пусто и язык не en.
	if ov, _ := movie["overview"].(string); strings.TrimSpace(ov) == "" && !strings.HasPrefix(strings.ToLower(lang), "en") {
		eq := url.Values{}
		eq.Set("language", "en-US")
		if b, e := cl.Fetch(ctx, typ+"/"+id, eq, cardTTL); e == nil {
			var en map[string]any
			if json.Unmarshal(b, &en) == nil {
				if eov, ok := en["overview"].(string); ok && strings.TrimSpace(eov) != "" {
					movie["overview"] = eov
				}
			}
		}
	}

	// 4) collection (если фильм входит в коллекцию) — results = parts[:19].
	if bc, ok := movie["belongs_to_collection"].(map[string]any); ok && bc != nil {
		if cid := mapStr(bc["id"]); cid != "" && cid != "0" {
			cq := url.Values{}
			cq.Set("language", lang)
			if b, e := cl.Fetch(ctx, "collection/"+cid, cq, cardTTL); e == nil {
				var col map[string]any
				if json.Unmarshal(b, &col) == nil {
					if parts, ok := col["parts"].([]any); ok {
						if len(parts) > 19 {
							parts = parts[:19]
						}
						col["results"] = parts
					}
					out.Collection = col
				}
			}
		}
	}

	wg.Wait()
	out.Movie = movie
	return out, nil
}

// cardVideos объединяет ролики на языке пользователя и (если язык не en) на en —
// как фронтовый videos().
func (c *Controller) cardVideos(ctx context.Context, typ, id, lang string) []any {
	cl := getHomeTMDB()
	langs := []string{lang}
	if !strings.HasPrefix(strings.ToLower(lang), "en") {
		langs = append(langs, "en-US")
	}
	var all []any
	for _, lg := range langs {
		vq := url.Values{}
		vq.Set("language", lg)
		b, e := cl.Fetch(ctx, typ+"/"+id+"/videos", vq, cardTTL)
		if e != nil {
			continue
		}
		var v struct {
			Results []any `json:"results"`
		}
		if json.Unmarshal(b, &v) == nil {
			all = append(all, v.Results...)
		}
	}
	return all
}
