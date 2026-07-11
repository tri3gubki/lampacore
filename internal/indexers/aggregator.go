// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package indexers

import (
	"context"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Aggregator fans a query out to multiple providers concurrently, then merges,
// de-duplicates and ranks their results.
//
// A failing provider never fails the whole search: its error is recorded in the
// corresponding SourceStatus and its results are simply absent.
type Aggregator struct {
	providers []Provider
}

// NewAggregator builds an aggregator over the given providers.
func NewAggregator(providers ...Provider) *Aggregator {
	return &Aggregator{providers: providers}
}

// aggregatorTimeout bounds a whole multi-source search so one hung tracker can't
// block an HTTP handler indefinitely (a slow RuTracker topic-resolve has been
// seen at ~31s; this leaves generous headroom over per-request client timeouts
// while still bounding the worst case). Results gathered before the deadline are
// still merged — providers report their own per-source errors.
const aggregatorTimeout = 60 * time.Second

// perSourceTimeout bounds ONE provider so a hung tracker can't block forever.
// RuTracker.org responds erratically (server-side: ~1.6s normally, but sometimes
// >12s — network/throttle variance), while Kinozal reliably returns in ~1s. Set to
// 30s by user choice: RuTracker is normally fast, and the rare slow search should
// be WAITED OUT (the user's stated patience ceiling) rather than cut — a slow
// search still returns RuTracker results. The aggregator waits for ALL sources
// (wg.Wait), so a slow RuTracker holds the whole response up to this bound; 30s <
// the client's 45s parser timeout, so no "parser not responding".
//
// NOTE: the circuit-breaker (sourceCooldown) was REMOVED by user choice — it put
// RuTracker on a 60s skip after a single slow-but-successful search, which felt
// like RuTracker "disappearing". Now every search tries RuTracker; if it's slow,
// we wait (up to perSourceTimeout) rather than skip. Trade-off accepted: during a
// real RuTracker slow-spell, each search waits up to 30s instead of being skipped.
const perSourceTimeout = 30 * time.Second

// Серверный КЭШ результатов (B): одинаковый запрос в пределах TTL не дёргает
// трекеры повторно. + singleflight: КОНКУРЕНТНЫЕ одинаковые запросы (prefetch+
// клик) выполняются ОДИН раз, остальные ждут общий результат.
//
// TTL по степени успеха ответа:
//   - полный (все источники ок, есть результаты) — 10 мин;
//   - частичный (есть результаты, но источник(и) с ошибкой) — 90с: следующий
//     запрос скоро ретраит упавший источник, но немедленный повтор (смена
//     сезона, повторное открытие) не молотит живой трекер и не ждёт второй
//     раз 30с-таймаут упавшего;
//   - чистый пустой (без ошибок, 0 раздач) — 2 мин: «ничего нет» — тоже ответ,
//     переоткрытие карточки не должно заново дёргать трекеры;
//   - всё упало без результатов — не кэшируем (следующий поиск — полный ретрай).
const searchCacheTTL = 10 * time.Minute

const searchCachePartialTTL = 90 * time.Second

const searchCacheEmptyTTL = 2 * time.Minute

type searchCacheEntry struct {
	resp Response
	exp  time.Time
}
type inflightCall struct {
	done chan struct{}
	resp Response
}

var (
	searchCache sync.Map // key -> searchCacheEntry
	inflight    sync.Map // key -> *inflightCall
)

func cacheKey(q Query) string {
	return q.Text + "\x00" + q.Type + "\x00" + strconv.FormatBool(q.Anim) + "\x00" + strings.Join(q.Categories, ",")
}

// FlushSearchCache сбрасывает кэш выдачи. Зовётся при смене настроек
// источников: исправленный пароль/включённый трекер должны работать сразу,
// а не по истечении TTL закэшированной старой выдачи.
func FlushSearchCache() {
	searchCache.Range(func(k, _ any) bool {
		searchCache.Delete(k)
		return true
	})
}

// Search: кэш + singleflight поверх реального фан-аута (doSearch).
func (a *Aggregator) Search(ctx context.Context, q Query) Response {
	key := cacheKey(q)
	if e, ok := searchCache.Load(key); ok {
		ce := e.(searchCacheEntry)
		if time.Now().Before(ce.exp) {
			return ce.resp
		}
		searchCache.Delete(key)
	}
	myCall := &inflightCall{done: make(chan struct{})}
	if c, loaded := inflight.LoadOrStore(key, myCall); loaded {
		call := c.(*inflightCall)
		select {
		case <-call.done:
			return call.resp
		case <-ctx.Done():
			return Response{Results: []Result{}, Sources: []SourceStatus{}}
		}
	}
	// Освобождение singleflight — в defer: паника в doSearch иначе оставляла
	// запись в inflight навсегда, и все будущие одинаковые запросы висели.
	resp := Response{Results: []Result{}, Sources: []SourceStatus{}}
	defer func() {
		myCall.resp = resp
		inflight.Delete(key)
		close(myCall.done)
	}()
	resp = a.doSearch(ctx, q)
	// Ноль источников — это НЕ «чистый пустой» ответ, а ещё-не-настроенный
	// бэк (first-run: фронт провижинит источники асинхронно). Кэшировать
	// нельзя: 2-мин TTL пустоты переживал появление источников, и первый
	// поиск пользователя «залипал пустым».
	if len(a.providers) == 0 {
		return resp
	}
	// TTL по степени успеха ответа (см. комментарий к константам выше).
	clean := true
	for _, s := range resp.Sources {
		if s.Err != nil {
			clean = false
			break
		}
	}
	var ttl time.Duration
	switch {
	case clean && len(resp.Results) > 0:
		ttl = searchCacheTTL
	case clean:
		ttl = searchCacheEmptyTTL
	case len(resp.Results) > 0:
		ttl = searchCachePartialTTL
	}
	if ttl > 0 {
		searchCache.Store(key, searchCacheEntry{resp: resp, exp: time.Now().Add(ttl)})
	}
	return resp
}

// doSearch queries every provider concurrently and returns merged results plus
// per-source diagnostics. Sources are reported in provider-registration order;
// results are de-duplicated and ranked by seeders (descending).
func (a *Aggregator) doSearch(ctx context.Context, q Query) Response {
	ctx, cancel := context.WithTimeout(ctx, aggregatorTimeout)
	defer cancel()

	type partial struct {
		status  SourceStatus
		results []Result
	}

	parts := make([]partial, len(a.providers))
	var wg sync.WaitGroup
	for i, p := range a.providers {
		wg.Add(1)
		go func(i int, p Provider) {
			defer wg.Done()
			id := p.ID()
			// Без circuit-breaker (убран по выбору юзера): источник пробуется КАЖДЫЙ
			// раз, медленный RuTracker не пропускаем, а ждём до perSourceTimeout.
			start := time.Now()
			sctx, scancel := context.WithTimeout(ctx, perSourceTimeout)
			defer scancel()
			res, err := p.Search(sctx, q)
			elapsed := time.Since(start)
			parts[i] = partial{
				status: SourceStatus{
					ID:           id,
					ResultsCount: len(res),
					Elapsed:      elapsed,
					Err:          err,
				},
				results: res,
			}
		}(i, p)
	}
	wg.Wait()

	merged := make([]Result, 0)
	sources := make([]SourceStatus, 0, len(parts))
	for _, part := range parts {
		sources = append(sources, part.status)
		merged = append(merged, part.results...)
	}

	merged = dedupe(merged)

	// Rank by relevance first, then seeders, then exact video bitrate. Relevance
	// (token overlap) keeps a wrong-but-popular release from outranking the
	// correct one; seeders favor a downloadable copy; video bitrate is the final
	// tie-breaker — we already paid to fetch it (extra request per row), so a
	// higher-bitrate copy should win among equally-seeded equals (rows with
	// bitrate 0 fall back to the seeders comparison cleanly). Scores precomputed
	// so the comparator stays cheap and stable.
	rel := make([]float64, len(merged))
	for i := range merged {
		rel[i] = Relevance(merged[i].Title, q.Text)
	}
	order := make([]int, len(merged))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		ia, ib := order[a], order[b]
		if rel[ia] != rel[ib] {
			return rel[ia] > rel[ib]
		}
		if merged[ia].Seeders != merged[ib].Seeders {
			return merged[ia].Seeders > merged[ib].Seeders
		}
		return merged[ia].VideoBitrateKbps > merged[ib].VideoBitrateKbps
	})
	ranked := make([]Result, len(merged))
	for i, o := range order {
		ranked[i] = merged[o]
	}

	return Response{Results: ranked, Sources: sources}
}

// dedupe collapses duplicate releases, keeping the best copy: most seeders, and
// among equally-seeded copies the one with the higher known video bitrate (the
// bitrate fetch was already paid for, so don't discard the better-quality copy).
// Releases are keyed by info hash when known, otherwise by normalized
// title + size — the same release re-listed by two indexers should collapse.
func dedupe(in []Result) []Result {
	seen := make(map[string]int, len(in)) // key -> index into out
	out := make([]Result, 0, len(in))
	for _, r := range in {
		key := dedupeKey(r)
		if idx, ok := seen[key]; ok {
			if preferResult(r, out[idx]) {
				out[idx] = mergeDup(r, out[idx])
			} else {
				out[idx] = mergeDup(out[idx], r)
			}
			continue
		}
		seen[key] = len(out)
		out = append(out, r)
	}
	return out
}

// mergeDup объединяет знания о ФИЗИЧЕСКИ ОДНОЙ раздаче (тот же info_hash) с
// разных трекеров в победителя дедупа: список трекеров-принадлежностей и
// лучший замер живости. Сидеры — max: рой у торрента общий, каждый трекер
// скрейпит его по-своему (kinozal показывал 138 там, где rutracker знал 459
// — репорт «Проект «Конец света»» 2026-07-02); занижать нечестно.
func mergeDup(win, lose Result) Result {
	set := map[string]bool{}
	list := []string{}
	add := func(ids []string, one string) {
		for _, id := range ids {
			if id != "" && !set[id] {
				set[id] = true
				list = append(list, id)
			}
		}
		if one != "" && !set[one] {
			set[one] = true
			list = append(list, one)
		}
	}
	add(win.Indexers, win.Indexer)
	add(lose.Indexers, lose.Indexer)
	win.Indexers = list
	// Fix C: победивший фолбэк (mytracker) не умеет скачивать настоящий
	// .torrent, а проигравший НАТИВНЫЙ дубль знал tracker-id — переносим его,
	// иначе «Скачать» деградировал в magnet/DHT (AUDIT-2026-07-09 P11).
	if win.Fallback && !lose.Fallback && lose.ID != "" {
		win.TorrentSrcIndexer, win.TorrentSrcID = lose.Indexer, lose.ID
	}
	if lose.Seeders > win.Seeders {
		win.Seeders = lose.Seeders
	}
	if lose.Leechers > win.Leechers {
		win.Leechers = lose.Leechers
	}
	if win.VideoBitrateKbps == 0 {
		win.VideoBitrateKbps = lose.VideoBitrateKbps
	}
	// Статус модерации знает только rutracker-копия — победа нативной
	// (kinozal) не должна его терять.
	if win.TorStatus == 0 {
		win.TorStatus = lose.TorStatus
	}
	return win
}

// preferResult reports whether candidate r should replace the currently-kept copy
// cur of the SAME release. A live (non-fallback, native-tracker) copy ALWAYS beats
// a fallback/cache (JacRed) copy — its seeders are fresh while the cache may be
// stale. Within the same tier, more seeders win, then higher known video bitrate.
// This makes JacRed a true gap-filler: it only surfaces releases no live tracker
// returned (a tracker that's missing it OR failed this search).
func preferResult(r, cur Result) bool {
	if r.Fallback != cur.Fallback {
		// Обычно живой нативный трекер бьёт кэш/фолбэк (его сидеры свежее, кэш
		// может протухнуть — см. TestDedupePrefersLiveOverStaleFallback). НО
		// нативный скрейп с 0 сидеров НЕ должен глушить ЖИВУЮ фолбэк-копию того же
		// релиза: rutor нередко листит раздачу, реально лежащую на RuTracker,
		// которую сам не трекает (→ 0 сидеров), а mytracker по неё знает свежие
		// сидеры (RuTracker-API). Раньше «нативный всегда бьёт фолбэк» оставлял
		// 0-сидерную rutor-копию и выбрасывал, напр., 10-сидерную mytracker —
		// хорошая раздача выглядела мёртвой и не попадала в топ (репорт «Доктор
		// Стоун»: muxed ТВ-4 часть 1 терялась за rutor-0с). Живой (>0) фолбэк
		// бьёт мёртвый (0) нативный; в остальном нативный по-прежнему приоритетен.
		if r.Fallback { // r — фолбэк, cur — нативный
			return cur.Seeders == 0 && r.Seeders > 0
		}
		// r — нативный, cur — фолбэк
		return !(r.Seeders == 0 && cur.Seeders > 0)
	}
	if r.Seeders != cur.Seeders {
		return r.Seeders > cur.Seeders
	}
	return r.VideoBitrateKbps > cur.VideoBitrateKbps
}

func dedupeKey(r Result) string {
	if r.InfoHash != "" {
		return "ih:" + strings.ToLower(r.InfoHash)
	}
	return "ts:" + strings.ToLower(strings.TrimSpace(r.Title)) + ":" + strconv.FormatInt(r.SizeBytes, 10)
}
