// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package controller

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/tri3gubki/palinkacore/internal/api"
	"github.com/tri3gubki/palinkacore/internal/httpclient"
	"github.com/tri3gubki/palinkacore/internal/indexers"
	"github.com/tri3gubki/palinkacore/internal/indexers/cardigann"
	"github.com/tri3gubki/palinkacore/internal/indexers/jacred"
	"github.com/tri3gubki/palinkacore/internal/utils"
)

// secretRedactionMask is what GetSettings substitutes for secret values
// (auth password, search-source API keys) so they never leave the server.
const secretRedactionMask = "********"

// Search implements GET /api/v1/search: it builds an aggregator from the
// configured search sources, fans the query out, and returns normalized,
// de-duplicated, ranked results plus per-source diagnostics.
func (c *Controller) Search(w http.ResponseWriter, r *http.Request, params api.SearchParams) {
	query := indexers.Query{Text: params.Query}
	if params.Type != nil {
		query.Type = string(*params.Type)
	}
	if params.Categories != nil {
		query.Categories = *params.Categories
	}
	// `anim=1` (animation/anime): read directly — not in the OpenAPI spec, the
	// validator ignores unknown query params. Tells providers to skip their
	// series/movie category filter (anime lives in separate tracker categories).
	if r.URL.Query().Get("anim") == "1" {
		query.Anim = true
	}

	resp := c.buildAggregator().Search(r.Context(), query)

	out := api.SearchResponse{
		Results: make([]api.SearchResult, 0, len(resp.Results)),
		Sources: make([]api.SearchSourceStatus, 0, len(resp.Sources)),
	}
	for _, res := range resp.Results {
		// Remember hash -> {indexer, id} so a later "download" can fetch the real
		// .torrent through the tracker session (Fix C: instant metadata).
		rememberTorrentSource(res.InfoHash, res.Indexer, res.ID)
		out.Results = append(out.Results, toAPIResult(res))
	}
	for _, s := range resp.Sources {
		status := api.SearchSourceStatus{
			ID:           s.ID,
			ResultsCount: s.ResultsCount,
			ElapsedMs:    s.Elapsed.Milliseconds(),
		}
		if s.Err != nil {
			status.Error = utils.Ptr(s.Err.Error())
		}
		out.Sources = append(out.Sources, status)
	}

	w.Header().Set("Content-Type", "application/json")

	// ★-ранжирование/отбор топ-1 считает КЛИЕНТ (release.js/shared.js): сервер
	// отдаёт только нормализованный список раздач. Логика отбора живёт в ОДНОМ
	// месте — раньше дублировалась здесь в Go (пакет ranking + парность JS↔Go),
	// удалено. Клиент сам собирает пул (в т.ч. слияние по альт-названиям) и ранжит.
	if err := json.NewEncoder(w).Encode(out); err != nil {
		api.HTTPError(w, err.Error(), http.StatusInternalServerError)
	}
}

// buildAggregator constructs a fresh aggregator from the current settings.
// Built per-request so that settings changes take effect without a restart.
func (c *Controller) buildAggregator() *indexers.Aggregator {
	c.mu.RLock()
	sources := c.settings.SearchSources
	c.mu.RUnlock()

	var providers []indexers.Provider
	if sources != nil {
		for _, s := range *sources {
			if s.Enabled != nil && !*s.Enabled {
				continue
			}
			switch s.Type {
			// prowlarr/torznab-клиенты удалены 2026-07-03 (генеральная уборка):
			// целевой стек — kinozal (cardigann) + mytracker (jacred), UI других
			// типов не создаёт.
			case api.Cardigann:
				if p := c.buildCardigannProvider(s); p != nil {
					providers = append(providers, p)
				}
			case api.Jacred:
				// Свой JacRed-агрегатор (кэш многих трекеров на чистой сети) —
				// мгновенно и переживает падение трекера. URL+apikey из настроек.
				providers = append(providers, jacred.New(
					s.ID,
					utils.Val(s.URL),
					utils.Val(s.APIKey),
				))
			}
		}
	}
	return indexers.NewAggregator(providers...)
}

// buildCardigannProvider constructs a Cardigann provider for a "cardigann"
// search source. The source ID doubles as the embedded definition ID (e.g.
// "rutracker").
//
// TODO(M5): the OpenAPI SearchSource type has no fields for tracker credentials
// (username/password/cookie). Until a config surface is added, creds are read
// from the environment, keyed by the upper-cased source ID:
//
//	PALINKACORE_CARDIGANN_<ID>_USERNAME
//	PALINKACORE_CARDIGANN_<ID>_PASSWORD
//	PALINKACORE_CARDIGANN_<ID>_COOKIE
//
// e.g. PALINKACORE_CARDIGANN_RUTRACKER_USERNAME. A source URL, when set, overrides
// the definition's default base URL. Real-tracker selectors in the bundled
// definitions still need verification against a live account before this path
// returns useful results.
func (c *Controller) buildCardigannProvider(s api.SearchSource) indexers.Provider {
	def, err := cardigann.LoadEmbeddedByID(s.ID)
	if err != nil {
		c.logger.Warn("cardigann: no embedded definition for source", "id", s.ID, "err", err)
		return nil
	}

	config := map[string]string{}
	if u := utils.Val(s.URL); u != "" {
		config["base_url"] = u
	}
	// Credentials from the stored settings take priority (the user enters them
	// in the UI). Environment variables are a fallback for headless/CLI setups.
	envPrefix := "PALINKACORE_CARDIGANN_" + strings.ToUpper(s.ID) + "_"
	setCred := func(key, settingVal, envName string) {
		if settingVal != "" {
			config[key] = settingVal
		} else if v := os.Getenv(envPrefix + envName); v != "" {
			config[key] = v
		}
	}
	setCred("username", utils.Val(s.Username), "USERNAME")
	setCred("password", utils.Val(s.Password), "PASSWORD")
	setCred("cookie", utils.Val(s.Cookie), "COOKIE")

	var opts []cardigann.Option
	// ECH по умолчанию ВКЛ (мягкая деградация на обычный TLS безопасна):
	// шифрует SNI → трекеры за Cloudflare пробиваются сквозь DPI проблемных
	// сетей (рабочий Wi-Fi и т.п.). PALINKACORE_DISABLE_ECH=1 — отключить.
	if os.Getenv("PALINKACORE_DISABLE_ECH") != "1" {
		opts = append(opts, cardigann.WithHTTPClient(&http.Client{
			Timeout:   30 * time.Second,
			Transport: httpclient.NewECHTransport(),
		}))
	}

	p, err := cardigann.New(def, config, opts...)
	if err != nil {
		c.logger.Warn("cardigann: failed to build provider", "id", s.ID, "err", err)
		return nil
	}
	return p
}

func categoriesOf(s api.SearchSource) []string {
	if s.Categories == nil {
		return nil
	}
	return *s.Categories
}

// redactSecret replaces a non-empty secret pointer's value with the mask, so
// credentials never leave the server via GET /settings.
func redactSecret(p **string) {
	if *p != nil && **p != "" {
		*p = utils.Ptr(secretRedactionMask)
	}
}

// preserveRedactedKeys returns incoming sources with any still-redacted secret
// (api_key, password, cookie) replaced by the previously stored value for the
// source with the same id. This keeps a GET (redacted) → PATCH round-trip from
// wiping real credentials when a settings UI writes back what it read.
//
// CRITICAL: the redaction mask must NEVER be persisted as a real credential.
// When incoming is the mask and there is no prior real value (fresh install,
// old==nil, or no matching source), unmaskSecret returns the prior value —
// which is nil there — so the field is cleared, not stored as "********".
// Persisting the mask silently broke Kinozal login for weeks (2026-07-08): the
// stored password WAS the mask, so every login attempt sent "********" and was
// rejected, and the whole listing collapsed to 0 without an error.
func preserveRedactedKeys(incoming []api.SearchSource, old *[]api.SearchSource) []api.SearchSource {
	type creds struct{ apiKey, password, cookie *string }
	oldByID := map[string]creds{}
	if old != nil {
		for _, s := range *old {
			oldByID[s.ID] = creds{s.APIKey, s.Password, s.Cookie}
		}
	}
	out := make([]api.SearchSource, len(incoming))
	for i, s := range incoming {
		prev := oldByID[s.ID]
		s.APIKey = unmaskSecret(s.APIKey, prev.apiKey)
		s.Password = unmaskSecret(s.Password, prev.password)
		s.Cookie = unmaskSecret(s.Cookie, prev.cookie)
		out[i] = s
	}
	return out
}

// unmaskSecret resolves an incoming secret against the previously stored value.
// A value equal to the redaction mask is a UI round-trip (read masked, wrote it
// back) → restore prev (nil when none, so the mask is NEVER stored). Any other
// value (including empty, which clears the field) passes through untouched.
func unmaskSecret(incoming, prev *string) *string {
	if incoming != nil && *incoming == secretRedactionMask {
		return prev
	}
	return incoming
}

func toAPIResult(r indexers.Result) api.SearchResult {
	out := api.SearchResult{
		Title:  r.Title,
		Magnet: r.Magnet,
	}
	if r.Indexer != "" {
		out.Indexer = utils.Ptr(r.Indexer)
	}
	if len(r.Indexers) > 1 {
		out.Indexers = utils.Ptr(r.Indexers)
	}
	if r.InfoHash != "" {
		out.InfoHash = utils.Ptr(r.InfoHash)
	}
	if r.SizeBytes != 0 {
		out.SizeBytes = utils.Ptr(r.SizeBytes)
	}
	out.Seeders = utils.Ptr(r.Seeders)
	out.Leechers = utils.Ptr(r.Leechers)
	if !r.PublishDate.IsZero() {
		out.PublishDate = utils.Ptr(r.PublishDate)
	}
	if len(r.Categories) > 0 {
		out.Categories = utils.Ptr(r.Categories)
	}
	if r.VideoBitrateKbps > 0 {
		out.VideoBitrateKbps = utils.Ptr(r.VideoBitrateKbps)
	}
	return out
}
