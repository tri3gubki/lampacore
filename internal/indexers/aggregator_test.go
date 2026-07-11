// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package indexers

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
)

// countingProvider tracks how many times Search was called (for cache tests).
type countingProvider struct {
	id    string
	calls *int32
}

func (c countingProvider) ID() string { return c.id }
func (c countingProvider) Search(_ context.Context, _ Query) ([]Result, error) {
	atomic.AddInt32(c.calls, 1)
	return []Result{{Title: "R", InfoHash: "h1", Seeders: 10}}, nil
}

func TestAggregatorSearchCaches(t *testing.T) {
	var calls int32
	a := NewAggregator(countingProvider{id: "c", calls: &calls})
	q := Query{Text: "cache-test-unique-xyz-2026"}
	r1 := a.Search(context.Background(), q)
	r2 := a.Search(context.Background(), q)
	if len(r1.Results) != 1 || len(r2.Results) != 1 {
		t.Fatalf("results: %d, %d (want 1, 1)", len(r1.Results), len(r2.Results))
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("provider called %d times, want 1 (2nd served from cache)", got)
	}
}

// failingCountingProvider errors every call (for partial-cache tests).
type failingCountingProvider struct {
	id    string
	calls *int32
}

func (f failingCountingProvider) ID() string { return f.id }
func (f failingCountingProvider) Search(_ context.Context, _ Query) ([]Result, error) {
	atomic.AddInt32(f.calls, 1)
	return nil, errors.New("connection refused")
}

// Частичный успех (один источник упал, но результаты есть) кэшируется на
// короткий TTL: немедленный повтор не молотит живой трекер и не ждёт второй
// раз таймаут упавшего.
func TestAggregatorCachesPartialSuccess(t *testing.T) {
	var good, bad int32
	a := NewAggregator(
		countingProvider{id: "good", calls: &good},
		failingCountingProvider{id: "bad", calls: &bad},
	)
	q := Query{Text: "partial-cache-test-unique-2026"}
	r1 := a.Search(context.Background(), q)
	r2 := a.Search(context.Background(), q)
	if len(r1.Results) != 1 || len(r2.Results) != 1 {
		t.Fatalf("results: %d, %d (want 1, 1)", len(r1.Results), len(r2.Results))
	}
	if g := atomic.LoadInt32(&good); g != 1 {
		t.Errorf("good provider called %d times, want 1 (2nd from partial cache)", g)
	}
	if b := atomic.LoadInt32(&bad); b != 1 {
		t.Errorf("bad provider called %d times, want 1 (2nd from partial cache)", b)
	}
}

// emptyCountingProvider returns no results and no error (clean empty).
type emptyCountingProvider struct {
	id    string
	calls *int32
}

func (e emptyCountingProvider) ID() string { return e.id }
func (e emptyCountingProvider) Search(_ context.Context, _ Query) ([]Result, error) {
	atomic.AddInt32(e.calls, 1)
	return nil, nil
}

// Чистый пустой ответ («ничего нет», без ошибок) тоже кэшируется — переоткрытие
// карточки не дёргает трекеры заново.
func TestAggregatorCachesCleanEmpty(t *testing.T) {
	var calls int32
	a := NewAggregator(emptyCountingProvider{id: "e", calls: &calls})
	q := Query{Text: "empty-cache-test-unique-2026"}
	a.Search(context.Background(), q)
	a.Search(context.Background(), q)
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("provider called %d times, want 1 (2nd from empty cache)", got)
	}
}

// Полный провал (ошибки и ноль результатов) НЕ кэшируется — следующий поиск
// делает полноценный ретрай.
func TestAggregatorDoesNotCacheTotalFailure(t *testing.T) {
	var calls int32
	a := NewAggregator(failingCountingProvider{id: "f", calls: &calls})
	q := Query{Text: "failure-no-cache-test-unique-2026"}
	a.Search(context.Background(), q)
	a.Search(context.Background(), q)
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Errorf("provider called %d times, want 2 (failure must not be cached)", got)
	}
}

// stubProvider is a Provider returning canned results/errors for tests.
type stubProvider struct {
	id      string
	results []Result
	err     error
}

func (s stubProvider) ID() string { return s.id }
func (s stubProvider) Search(_ context.Context, _ Query) ([]Result, error) {
	return s.results, s.err
}

func TestAggregatorMergeAndRank(t *testing.T) {
	a := NewAggregator(
		stubProvider{id: "a", results: []Result{
			{Title: "Low seeders", InfoHash: "aaa", Seeders: 5},
			{Title: "High seeders", InfoHash: "bbb", Seeders: 99},
		}},
		stubProvider{id: "b", results: []Result{
			{Title: "Mid seeders", InfoHash: "ccc", Seeders: 50},
		}},
	)

	resp := a.doSearch(context.Background(), Query{Text: "x"})

	if len(resp.Results) != 3 {
		t.Fatalf("got %d results, want 3", len(resp.Results))
	}
	// Ranked by seeders desc.
	if resp.Results[0].Seeders != 99 || resp.Results[1].Seeders != 50 || resp.Results[2].Seeders != 5 {
		t.Errorf("results not ranked by seeders desc: %+v", resp.Results)
	}
	if len(resp.Sources) != 2 {
		t.Fatalf("got %d sources, want 2", len(resp.Sources))
	}
}

func TestAggregatorDedupeByInfoHash(t *testing.T) {
	a := NewAggregator(
		stubProvider{id: "a", results: []Result{
			{Title: "Sintel (tracker A)", InfoHash: "DEAD", Seeders: 10},
		}},
		stubProvider{id: "b", results: []Result{
			{Title: "Sintel (tracker B)", InfoHash: "dead", Seeders: 30}, // same hash, different case
		}},
	)

	resp := a.doSearch(context.Background(), Query{Text: "x"})

	if len(resp.Results) != 1 {
		t.Fatalf("got %d results, want 1 (deduped)", len(resp.Results))
	}
	// The higher-seeded copy survives.
	if resp.Results[0].Seeders != 30 {
		t.Errorf("kept Seeders=%d, want 30 (the better-seeded copy)", resp.Results[0].Seeders)
	}
}

func TestAggregatorDedupeByTitleSizeWhenNoHash(t *testing.T) {
	a := NewAggregator(
		stubProvider{id: "a", results: []Result{
			{Title: "Some Movie 1080p", SizeBytes: 2000, Seeders: 4},
			{Title: "some movie 1080p", SizeBytes: 2000, Seeders: 8}, // dup (case-insensitive)
			{Title: "Some Movie 1080p", SizeBytes: 9999, Seeders: 1}, // different size = distinct
		}},
	)

	resp := a.doSearch(context.Background(), Query{Text: "x"})

	if len(resp.Results) != 2 {
		t.Fatalf("got %d results, want 2", len(resp.Results))
	}
}

func TestAggregatorFailingProviderDoesNotFailSearch(t *testing.T) {
	a := NewAggregator(
		stubProvider{id: "good", results: []Result{{Title: "ok", InfoHash: "x", Seeders: 1}}},
		stubProvider{id: "bad", err: errors.New("connection refused")},
	)

	resp := a.doSearch(context.Background(), Query{Text: "x"})

	if len(resp.Results) != 1 {
		t.Fatalf("got %d results, want 1 (good provider only)", len(resp.Results))
	}
	if len(resp.Sources) != 2 {
		t.Fatalf("got %d sources, want 2", len(resp.Sources))
	}

	var bad *SourceStatus
	for i := range resp.Sources {
		if resp.Sources[i].ID == "bad" {
			bad = &resp.Sources[i]
		}
	}
	if bad == nil {
		t.Fatal("missing status for 'bad' source")
	}
	if bad.Err == nil {
		t.Error("expected error recorded for failing provider")
	}
	if bad.ResultsCount != 0 {
		t.Errorf("bad.ResultsCount = %d, want 0", bad.ResultsCount)
	}
}

func TestAggregatorNoProviders(t *testing.T) {
	a := NewAggregator()
	resp := a.doSearch(context.Background(), Query{Text: "x"})
	if len(resp.Results) != 0 {
		t.Errorf("got %d results, want 0", len(resp.Results))
	}
	if len(resp.Sources) != 0 {
		t.Errorf("got %d sources, want 0", len(resp.Sources))
	}
}

// Регрессия AUDIT-2026-07-09 I1 (first-run): пустой ответ агрегатора БЕЗ
// источников кэшироваться не должен — источники появляются асинхронно
// (фронт провижинит настройки после первого старта), а 2-мин TTL пустоты
// «залипал» первый пользовательский поиск уже ПОСЛЕ их появления.
func TestAggregatorNoProvidersDoesNotPoisonCache(t *testing.T) {
	q := Query{Text: "first-run-no-providers-unique-2026"}
	empty := NewAggregator()
	if resp := empty.Search(context.Background(), q); len(resp.Results) != 0 {
		t.Fatalf("want empty response from empty aggregator")
	}

	// Источник «появился» (провижининг догнал) — тот же запрос обязан
	// пойти в провайдер, а не вернуться пустым из кэша.
	var calls int32
	withProvider := NewAggregator(countingProvider{id: "c", calls: &calls})
	resp := withProvider.Search(context.Background(), q)
	if len(resp.Results) != 1 {
		t.Fatalf("got %d results, want 1 (кэш пустоты не должен пережить появление источника)", len(resp.Results))
	}
	if atomic.LoadInt32(&calls) != 1 {
		t.Errorf("provider not called — served from poisoned cache")
	}
}

// Живой нативный источник бьёт фолбэк на одном релизе (его МЕТАДАННЫЕ/ярлык
// приоритетнее), но сидеры после слияния = MAX двух замеров: рой у торрента
// общий, каждый трекер скрейпит его по-своему, а единственный фолбэк-источник
// (mytracker) держит сидеры свежими через RuTracker-API — кейс «протухшего
// кэша jac-red» ушёл вместе с внешним jacred (2026-07-01). Репорт «Проект
// «Конец света»»: kinozal показывал 138 там, где rutracker знал 459.
// Регрессия AUDIT-2026-07-09 P11: когда живой фолбэк побеждает мёртвый натив
// (Fix «Доктор Стоун»), нативный tracker-id обязан переехать в победителя —
// иначе «Скачать» деградирует из настоящего .torrent в magnet/DHT.
func TestMergeDupCarriesNativeTorrentSource(t *testing.T) {
	out := dedupe([]Result{
		{Title: "dead native", InfoHash: "abc", Seeders: 0, Fallback: false, Indexer: "kinozal", ID: "12345"},
		{Title: "live fallback", InfoHash: "abc", Seeders: 40, Fallback: true, Indexer: "mytracker"},
	})
	if len(out) != 1 {
		t.Fatalf("want 1 result, got %d", len(out))
	}
	r := out[0]
	if !r.Fallback || r.Seeders != 40 {
		t.Fatalf("живой фолбэк должен победить мёртвый натив: %+v", r)
	}
	if r.TorrentSrcIndexer != "kinozal" || r.TorrentSrcID != "12345" {
		t.Fatalf("нативная пара (indexer,id) потеряна: %+v", r)
	}
}

func TestDedupePrefersLiveOverStaleFallback(t *testing.T) {
	out := dedupe([]Result{
		{Title: "fallback (mytracker 500)", InfoHash: "abc", Seeders: 500, Fallback: true},
		{Title: "live (kinozal 50)", InfoHash: "abc", Seeders: 50, Fallback: false},
	})
	if len(out) != 1 {
		t.Fatalf("want 1 deduped, got %d", len(out))
	}
	if out[0].Fallback || out[0].Title != "live (kinozal 50)" {
		t.Errorf("нативная копия должна победить (ярлык/метаданные), got %q (fallback=%v)",
			out[0].Title, out[0].Fallback)
	}
	if out[0].Seeders != 500 {
		t.Errorf("сидеры = max замеров (рой общий), want 500, got %d", out[0].Seeders)
	}
}

// Регресс (репорт «Доктор Стоун»): тот же релиз есть и у нативного rutor (0
// сидеров — он его реально не трекает), и у фолбэк-mytracker (свежие 10 по
// RuTracker-API). Раньше «нативный всегда бьёт фолбэк» оставлял мёртвую 0с-копию
// и хорошая раздача не попадала в топ. Теперь живой (>0) фолбэк бьёт мёртвый (0)
// нативный — порядок появления (rutor раньше mytracker) не должен влиять.
func TestDedupeFreshFallbackBeatsDeadNative(t *testing.T) {
	out := dedupe([]Result{
		{Title: "native rutor (dead 0)", InfoHash: "55331d0c", Seeders: 0, Fallback: false},
		{Title: "fallback mytracker (live 10)", InfoHash: "55331d0c", Seeders: 10, Fallback: true},
	})
	if len(out) != 1 {
		t.Fatalf("want 1 deduped, got %d", len(out))
	}
	if out[0].Seeders != 10 {
		t.Errorf("live fallback (10) must beat dead native (0); got %q (fallback=%v seeders=%d)",
			out[0].Title, out[0].Fallback, out[0].Seeders)
	}
}

func TestDedupeFallbackFillsGap(t *testing.T) {
	out := dedupe([]Result{
		{Title: "live only", InfoHash: "aaa", Seeders: 10, Fallback: false},
		{Title: "cache only", InfoHash: "bbb", Seeders: 5, Fallback: true},
	})
	if len(out) != 2 {
		t.Fatalf("fallback-only release must be kept; want 2, got %d", len(out))
	}
}

// Дедуп кросс-трекерного ДУБЛЯ (kinozal зеркалит rutracker-торрент тем же
// info_hash): победитель получает членство в ОБОИХ трекерах и лучший замер
// живости (рой общий — kinozal показывал 138 там, где rutracker знал 459).
func TestDedupeMergesCrossTrackerDuplicate(t *testing.T) {
	in := []Result{
		{Title: "Movie 4K HDR", InfoHash: "ab12", Indexer: "kinozal", Seeders: 138, Fallback: false},
		{Title: "Movie 4K HDR", InfoHash: "ab12", Indexer: "rutracker", Seeders: 459, Fallback: true},
	}
	out := dedupe(in)
	if len(out) != 1 {
		t.Fatalf("ожидал 1 результат после дедупа, получил %d", len(out))
	}
	r := out[0]
	if r.Indexer != "kinozal" {
		t.Errorf("победитель должен остаться нативным kinozal, получил %q", r.Indexer)
	}
	if r.Seeders != 459 {
		t.Errorf("сидеры должны быть max(138,459)=459, получил %d", r.Seeders)
	}
	want := map[string]bool{"kinozal": true, "rutracker": true}
	if len(r.Indexers) != 2 || !want[r.Indexers[0]] || !want[r.Indexers[1]] {
		t.Errorf("членство должно быть [kinozal rutracker], получил %v", r.Indexers)
	}
}
