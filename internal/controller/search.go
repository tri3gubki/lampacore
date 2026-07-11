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
		// .torrent through the tracker session (Fix C: instant metadata). Когда
		// победитель дедупа — фолбэк, нативную пару сохранил mergeDup.
		srcIndexer, srcID := res.Indexer, res.ID
		if res.TorrentSrcIndexer != "" && res.TorrentSrcID != "" {
			srcIndexer, srcID = res.TorrentSrcIndexer, res.TorrentSrcID
		}
		rememberTorrentSource(res.InfoHash, srcIndexer, srcID)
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

// providerCacheEntry — живой провайдер + fingerprint конфига, из которого он
// собран. Совпал fingerprint → переиспользуем (cardigann-сессия с cookie jar
// живёт между запросами, loginVerifyTTL работает); нет → пересобираем.
type providerCacheEntry struct {
	fingerprint string
	provider    indexers.Provider
}

// sourceFingerprint — конфиг источника, влияющий на провайдер. Включает
// резолвнутые env-фолбэки кредов: смена настроек меняет fingerprint → rebuild.
func sourceFingerprint(s api.SearchSource, creds map[string]string) string {
	return string(s.Type) + "\x00" + utils.Val(s.URL) + "\x00" + utils.Val(s.APIKey) +
		"\x00" + creds["username"] + "\x00" + creds["password"] + "\x00" + creds["cookie"]
}

// buildAggregator constructs an aggregator from the current settings.
// Агрегатор per-request (дёшев), но ПРОВАЙДЕРЫ живут в providerCache:
// раньше каждый некэшированный поиск и каждое «Скачать» создавали свежую
// cardigann-сессию → POST takelogin.php на КАЖДЫЙ запрос (риск
// анти-brute-force у Кинозала + лишний RTT). Настройки меняются без
// рестарта, как и прежде: несовпадение fingerprint пересобирает провайдер.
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
			if p := c.providerForSource(s); p != nil {
				providers = append(providers, p)
			}
		}
	}
	return indexers.NewAggregator(providers...)
}

// providerForSource — живой провайдер источника из кэша (fingerprint совпал)
// или свежесобранный. Единая точка для поиска и «Скачать»: у обоих одна
// cardigann-сессия.
func (c *Controller) providerForSource(s api.SearchSource) indexers.Provider {
	creds := c.sourceCreds(s)
	fp := sourceFingerprint(s, creds)
	if e, ok := c.providerCache.Load(s.ID); ok {
		if entry := e.(providerCacheEntry); entry.fingerprint == fp {
			return entry.provider
		}
	}
	var p indexers.Provider
	switch s.Type {
	// prowlarr/torznab-клиенты удалены 2026-07-03 (генеральная уборка):
	// целевой стек — kinozal (cardigann) + mytracker (jacred), UI других
	// типов не создаёт.
	case api.Cardigann:
		p = c.buildCardigannProvider(s, creds)
	case api.Jacred:
		// Свой JacRed-агрегатор (кэш многих трекеров на чистой сети) —
		// мгновенно и переживает падение трекера. URL+apikey из настроек.
		p = jacred.New(s.ID, utils.Val(s.URL), utils.Val(s.APIKey))
	}
	if p != nil {
		c.providerCache.Store(s.ID, providerCacheEntry{fingerprint: fp, provider: p})
	}
	return p
}

// sourceCreds — креды источника: настройки из UI приоритетнее, env — фолбэк
// для headless-установок (PALINKACORE_CARDIGANN_<ID>_USERNAME/PASSWORD/COOKIE).
func (c *Controller) sourceCreds(s api.SearchSource) map[string]string {
	envPrefix := "PALINKACORE_CARDIGANN_" + strings.ToUpper(s.ID) + "_"
	creds := map[string]string{}
	pick := func(key, settingVal, envName string) {
		if settingVal != "" {
			creds[key] = settingVal
		} else if v := os.Getenv(envPrefix + envName); v != "" {
			creds[key] = v
		}
	}
	pick("username", utils.Val(s.Username), "USERNAME")
	pick("password", utils.Val(s.Password), "PASSWORD")
	pick("cookie", utils.Val(s.Cookie), "COOKIE")
	return creds
}

// buildCardigannProvider constructs a Cardigann provider for a "cardigann"
// search source. The source ID doubles as the embedded definition ID (e.g.
// "rutracker"). creds — от sourceCreds (настройки UI приоритетнее env).
// A source URL, when set, overrides the definition's default base URL.
func (c *Controller) buildCardigannProvider(s api.SearchSource, creds map[string]string) indexers.Provider {
	def, err := cardigann.LoadEmbeddedByID(s.ID)
	if err != nil {
		c.logger.Warn("cardigann: no embedded definition for source", "id", s.ID, "err", err)
		return nil
	}

	config := map[string]string{}
	if u := utils.Val(s.URL); u != "" {
		config["base_url"] = u
	}
	for k, v := range creds {
		config[k] = v
	}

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
	if r.TorStatus != 0 {
		out.TorStatus = utils.Ptr(r.TorStatus)
	}
	return out
}
