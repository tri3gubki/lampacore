// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package cardigann

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"

	"github.com/tri3gubki/palinkacore/internal/indexers"
)

// maxMediaInfo bounds how many top candidates get an extra detail-page fetch to
// read the exact video bitrate (MediaInfo). Each is an extra request, but the
// exact bitrate is what lets ranking distinguish a genuinely high-bitrate
// release from an audio-bloated one (the frontend falls back to a typical-source
// estimate without it). 18 covers more of the top tier (e.g. all 4K-HDR
// candidates of a popular title) at a modest per-search cost; raise carefully —
// too high risks tracker rate-limiting.
const maxMediaInfo = 18

// Adaptive resolve gate (see resolveMagnets): before spending per-row tracker
// requests on magnets/bitrate, skip rows the frontend would obviously drop.
const (
	// resolveRelGate — conservative relevance floor (frontend gate is 0.6); only
	// skips clearly-unrelated titles. Low on purpose: the backend scores relevance
	// against a single query (localized+year) while the frontend uses orig+alt
	// titles too, so borderline rows are kept for the frontend to judge.
	resolveRelGate = 0.30
	// resolveFloor — always resolve at least this many top-by-relevance rows, even
	// if they fail the gate (safety against an over-strict gate on odd titles).
	resolveFloor = 8
	// movieResolveCap — extra ceiling for MOVIE searches, below the per-definition
	// max_resolve. A film has ONE file per release, and the client buckets to ≤10
	// per quality (~15 shown after the health filter), so resolving the full
	// max_resolve (60 on Kinozal) is wasted requests. Series/anime are exempt:
	// multi-season packs mean many legitimate distinct releases, so they keep the
	// full (high) max_resolve. Effect: blockbusters cost ~half the requests; rich
	// multi-season shows still resolve deeply.
	movieResolveCap = 30
)

// videoBitrateRe pulls the video-stream bitrate out of a Kinozal detail page.
// Real format: "<b>Видео:</b> MPEG-H HEVC, 31.9 Мбит/с, 3840x2160, ...".
// Tolerant of Кбит/Мбит, Latin mbps/kbps and space-grouped thousands
// ("8 500 Кбит/с"); stays on the "Видео:" line. The number class allows inner
// spaces/nbsp (stripped before parsing).
var videoBitrateRe = regexp.MustCompile(`(?i)Видео:[^\n]*?(\d{1,3}(?:[ \x{00A0}]\d{3})+|\d+(?:[.,]\d+)?)\s*(Мбит|Кбит|mbps|kbps|mb/s|kb/s)`)

// parseVideoBitrate returns the video bitrate in kbps, or 0 if not found.
func parseVideoBitrate(body string) int {
	m := videoBitrateRe.FindStringSubmatch(body)
	if len(m) < 3 {
		return 0
	}
	num, err := strconv.ParseFloat(cleanNumber(m[1]), 64)
	if err != nil || num <= 0 {
		return 0
	}
	u := strings.ToLower(m[2])
	if strings.HasPrefix(u, "м") || strings.HasPrefix(u, "m") {
		return int(num * 1000) // Мбит/с / mbps → kbps
	}
	return int(num) // Кбит/с / kbps
}

// cleanNumber drops all spaces (incl. nbsp thousands separators) and turns a
// decimal comma into a dot, so "8 500" → "8500" and "12,5" → "12.5".
func cleanNumber(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s)
	return strings.ReplaceAll(s, ",", ".")
}

const defaultTimeout = 30 * time.Second

// defaultMaxResolve bounds how many rows get a secondary hash-resolver fetch.
const defaultMaxResolve = 25

// hashResolveConcurrency limits parallel resolver fetches (be gentle on trackers).
const hashResolveConcurrency = 5

// Provider implements indexers.Provider by driving a single tracker Definition.
type Provider struct {
	def     *Definition
	config  map[string]string
	session *session
}

// Option customizes a Provider.
type Option func(*options)

type options struct {
	client *http.Client
}

// WithHTTPClient overrides the HTTP client (used in tests). The client's cookie
// jar is reused if present, otherwise a fresh jar is attached.
func WithHTTPClient(c *http.Client) Option {
	return func(o *options) { o.client = c }
}

// New builds a Cardigann provider from a definition and user config. Config keys
// of interest: "username", "password", "cookie", "base_url".
func New(def *Definition, config map[string]string, opts ...Option) (*Provider, error) {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	client := o.client
	if client == nil {
		client = &http.Client{Timeout: defaultTimeout}
	}
	sess, err := newSession(def, config, client)
	if err != nil {
		return nil, err
	}
	return &Provider{def: def, config: config, session: sess}, nil
}

// ID implements indexers.Provider.
func (p *Provider) ID() string { return p.def.ID }

// DownloadTorrent implements indexers.TorrentDownloader (Fix C): it fetches the
// real .torrent file for a release id through the authenticated session, so the
// engine can add it WITH metadata (instant) instead of a bare magnet that must
// resolve over DHT (~30s; unreliable for private trackers). Returns the raw
// bencode bytes. Errors are non-fatal upstream — the caller falls back to magnet.
func (p *Provider) DownloadTorrent(ctx context.Context, id string) ([]byte, error) {
	if p.def.Search.Download == nil {
		return nil, fmt.Errorf("cardigann %s: no download resolver", p.def.ID)
	}
	if id == "" {
		return nil, fmt.Errorf("cardigann %s: empty release id", p.def.ID)
	}
	if err := p.session.ensureLoggedIn(ctx); err != nil {
		return nil, fmt.Errorf("cardigann %s: login: %w", p.def.ID, err)
	}
	pathTmpl, err := render(p.def.Search.Download.Path, templateContext{Config: p.config, Fields: map[string]string{"id": id}})
	if err != nil || pathTmpl == "" {
		return nil, fmt.Errorf("cardigann %s: render download path: %w", p.def.ID, err)
	}
	resolved, err := p.session.resolve(pathTmpl)
	if err != nil {
		return nil, fmt.Errorf("cardigann %s: resolve download url: %w", p.def.ID, err)
	}
	body, status, err := p.session.rawGetBytes(ctx, resolved)
	if err != nil {
		return nil, fmt.Errorf("cardigann %s: fetch torrent: %w", p.def.ID, err)
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("cardigann %s: download status %d", p.def.ID, status)
	}
	// A .torrent is a bencoded dict — starts with 'd'. Anything else (HTML login
	// page, error) is rejected so the caller falls back to the magnet.
	if len(body) < 64 || body[0] != 'd' {
		return nil, fmt.Errorf("cardigann %s: not a torrent file (%d bytes)", p.def.ID, len(body))
	}
	return body, nil
}

// Search implements indexers.Provider: it ensures a live session, builds and
// fetches the search URL, then scrapes each row into an indexers.Result.
func (p *Provider) Search(ctx context.Context, q indexers.Query) ([]indexers.Result, error) {
	if err := p.session.ensureLoggedIn(ctx); err != nil {
		return nil, fmt.Errorf("cardigann %s: login: %w", p.def.ID, err)
	}

	searchURL, err := p.buildSearchURL(q)
	if err != nil {
		return nil, err
	}

	pages := p.def.Search.Pages
	if pages < 1 || p.def.Search.PageInput == "" {
		pages = 1
	}

	var items []pendingRow
	seenIDs := map[string]bool{}
	for pi := 0; pi < pages; pi++ {
		pageURL := searchURL
		if pi > 0 {
			sep := "&"
			if !strings.Contains(pageURL, "?") {
				sep = "?"
			}
			pageURL += sep + url.QueryEscape(p.def.Search.PageInput) + "=" + strconv.Itoa(p.def.Search.PageStart+pi)
		}

		// Ретрай запроса поиска: отказы RuTracker поштучные (ECH/origin флапают),
		// один EOF/521 не должен превращаться в «пусто». Kinozal обычно с 1-й.
		doc, err := p.session.getRetry(ctx, pageURL, 3)
		if err != nil {
			if pi > 0 {
				break // доп-страница упала — работаем с тем, что собрали
			}
			return nil, err
		}

		rows := newDocument(doc).Find(p.def.Search.Rows)
		added := 0
		rows.Each(func(_ int, row *Selection) {
			if it, ok := p.rowToResult(row); ok {
				// Дедуп меж страницами: граница может съехать между запросами.
				key := it.res.ID
				if key == "" {
					key = it.res.Title + "|" + strconv.FormatInt(it.res.SizeBytes, 10)
				}
				if seenIDs[key] {
					return
				}
				seenIDs[key] = true
				items = append(items, it)
				added++
			}
		})
		if added == 0 {
			break // страница пуста — дальше листать нечего
		}
	}

	// Trackers that expose neither magnet nor hash in the listing (Kinozal):
	// resolve a real info hash per row via a secondary request, bounded to the
	// top rows by seeders so we don't hammer the tracker.
	if p.def.Search.HashResolver != nil {
		// Series/anime get the full (high) resolve budget — many legit season packs;
		// a single-file movie is capped lower (the client shows ≤10/quality anyway).
		seriesLike := q.Type == "tvsearch" || q.Anim
		p.resolveMagnets(ctx, items, q.Text, seriesLike)
	}

	results := make([]indexers.Result, 0, len(items))
	for _, it := range items {
		if it.res.Magnet != "" {
			results = append(results, it.res)
		}
	}
	// Резолв оборвался по таймауту/отмене — ответ ЧАСТИЧНЫЙ, говорим об этом
	// честно: иначе агрегатор кэшировал усечённый (или пустой) список как
	// «чистый успех» на 10 минут (родственник «Кинозал 0 результатов без
	// ошибки», AUDIT-2026-07-09 P2). С ошибкой он ляжет в кэш на 90с.
	if err := ctx.Err(); err != nil && len(items) > 0 {
		return results, fmt.Errorf("cardigann %s: hash resolve truncated: %w", p.def.ID, err)
	}
	return results, nil
}

// pendingRow is a parsed row plus its extracted field values (needed by the
// hash-resolver path template).
type pendingRow struct {
	res    indexers.Result
	fields map[string]string
}

// resolveMagnets fills in Magnet/InfoHash for rows that lack one, via the
// definition's HashResolver. Only the top maxResolve candidate rows are resolved
// (concurrently); the rest are left without a magnet and dropped by Search.
//
// Candidates are ordered by RELEVANCE to the query first, then by seeders — so
// the limited resolve budget goes to rows that actually match what the user
// searched for, not merely the most-seeded ones. Without this, a correct but
// less-seeded release ranked below the seeder cutoff never gets a magnet and so
// is invisible to the client (the old "top-N by seeders" accuracy ceiling).
func (p *Provider) resolveMagnets(ctx context.Context, items []pendingRow, query string, seriesLike bool) {
	re, err := regexp.Compile(p.def.Search.HashResolver.Pattern)
	if err != nil {
		return // bad pattern in definition — leave rows unresolved
	}

	// Candidates: rows still missing a magnet, ordered by (relevance, seeders).
	idx := make([]int, 0, len(items))
	for i := range items {
		if items[i].res.Magnet == "" {
			idx = append(idx, i)
		}
	}
	rel := make(map[int]float64, len(idx))
	for _, i := range idx {
		rel[i] = indexers.Relevance(items[i].res.Title, query)
	}
	sort.SliceStable(idx, func(a, b int) bool {
		if rel[idx[a]] != rel[idx[b]] {
			return rel[idx[a]] > rel[idx[b]]
		}
		return items[idx[a]].res.Seeders > items[idx[b]].res.Seeders
	})
	hardMax := p.def.Search.HashResolver.MaxResolve
	if hardMax <= 0 {
		hardMax = defaultMaxResolve
	}
	// Movies need fewer resolves than the definition's max_resolve (one file per
	// release, client shows ≤10/quality); series/anime keep the full budget.
	if !seriesLike && hardMax > movieResolveCap {
		hardMax = movieResolveCap
	}
	// Which quality buckets ("4khdr"/"4k"/"1080"/… ) contain a PREMIUM source
	// (remux/bluray/webdl) across the listing — junk (webrip/hdtv/dvd/hdrip) at
	// such a bucket is redundant and the frontend hides it, so we skip resolving
	// it. ТОЛЬКО ЖИВЫЕ строки (Seeders ≥ 1): мёртвый 0-сидовый WEB-DL сам гейт
	// не пройдёт, но раньше глушил живой HDTV своего бакета → бакет пустел
	// целиком ещё на бэке (AUDIT-2026-07-09 P3, семья бага «мёртвый натив
	// маскировал живой фолбэк»). The frontend applies the same floor again on
	// the COMBINED pool.
	premiumByBucket := make(map[string]bool)
	for i := range items {
		if items[i].res.Seeders >= 1 && isPremiumSource(items[i].res.Title) {
			premiumByBucket[qualityKey(items[i].res.Title)] = true
		}
	}

	// Adaptive selection: spend the resolve budget only on rows the frontend would
	// actually SHOW. idx is already sorted by (relevance, seeders). Keep the top
	// resolveFloor unconditionally (safety), then any further row passing a cheap
	// listing-only gate (no extra request), capped at hardMax:
	//   - alive, relevant, not cam/screener, not a disc image (as before);
	//   - qualityKey != "" — has a detectable resolution / SD source; the frontend
	//     bucketize drops the rest, so resolving them is pure waste (~21% of rows);
	//   - not dominated junk — a webrip/hdtv/dvd/hdrip when a premium source shares
	//     its quality bucket (the premium wins; mirror of the frontend floor).
	// So the count adapts to the title: trash/invisible → few requests; rich →
	// up to hardMax.
	// Full gated set — EVERY row the frontend might show (the gate is listing-only,
	// costs no extra request). Stays ordered by (relevance, seeders).
	gated := make([]int, 0, len(idx))
	for rank, i := range idx {
		title := items[i].res.Title
		qk := qualityKey(title)
		gatePass := items[i].res.Seeders >= 1 &&
			rel[i] >= resolveRelGate &&
			!isTrashTitle(title) &&
			!isDiscImage(title) &&
			qk != "" &&
			!(isJunkSource(title) && premiumByBucket[qk])
		if rank < resolveFloor || gatePass {
			gated = append(gated, i)
		}
	}

	// Batch-API hash resolve (e.g. RuTracker): ONE request resolves ALL ids at once
	// via a separate, un-throttled API host (api.rutracker.cc) — so resolve the FULL
	// gated set, NOT just hardMax. Pre-API this was capped (max_resolve) because each
	// resolve was a heavy per-topic fetch that throttled the forum; the batch call
	// makes that cap pointless → more candidates reach the client at ZERO extra cost
	// (more alternatives, better recall on niche / multi-season packs). Rows it fills
	// are skipped by the per-row loop below; misses fall back to the bounded per-row
	// resolver.
	if p.def.Search.ApiHashResolver != nil {
		p.resolveHashesAPI(ctx, items, gated)
	}

	// Per-row budget — Kinozal's per-row hash resolve + bitrate, and the per-row
	// FALLBACK for ids the batch API missed — stays capped at hardMax. A tracker
	// WITHOUT a batch API (Kinozal), or a batch-host outage, must not trigger a burst
	// of throttling per-topic fetches; only the (free) batch path is uncapped.
	idx = gated
	if len(idx) > hardMax {
		idx = idx[:hardMax]
	}

	// Which rows get the extra video-bitrate fetch (one request each). Only when
	// the provider declares a BitrateResolver (Kinozal yes, RuTracker no — so
	// RuTracker no longer wastes up to maxMediaInfo failed requests per search).
	// Budget = maxMediaInfo, distributed BY BUCKET so the top of each quality
	// bucket (the ★ candidates) is covered first, then deeper rows — instead of
	// the first-N-by-(rel,seeders) which often left a bucket's leader at bitrate 0.
	// Bitrate affects ranking only, never the visible set, so this is recall-neutral.
	bitrate := make(map[int]bool)
	if p.def.Search.BitrateResolver != nil {
		perBucket := make(map[string]int)
		// Pass 1: top-2 per bucket (idx is ordered by rel,seeders → bucket leaders first).
		for _, i := range idx {
			if len(bitrate) >= maxMediaInfo {
				break
			}
			qk := qualityKey(items[i].res.Title)
			if perBucket[qk] < 2 {
				bitrate[i] = true
				perBucket[qk]++
			}
		}
		// Pass 2: fill any remaining budget by rank order.
		for _, i := range idx {
			if len(bitrate) >= maxMediaInfo {
				break
			}
			bitrate[i] = true
		}
	}

	concurrency := p.def.Search.HashResolver.Concurrency
	if concurrency <= 0 {
		concurrency = hashResolveConcurrency
	}
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	for _, i := range idx {
		needHash := items[i].res.Magnet == "" // не зарезолвлен batch-API → per-row fallback
		needBitrate := bitrate[i]
		if !needHash && !needBitrate {
			continue // RuTracker: магнит из API, битрейта нет → делать нечего (мгновенно)
		}
		wg.Add(1)
		go func(i int, needHash, needBitrate bool) {
			defer wg.Done()
			// Acquire a slot, but bail out promptly if the search was cancelled —
			// otherwise queued workers block and wg.Wait() hangs the whole Search.
			select {
			case <-ctx.Done():
				return
			case sem <- struct{}{}:
			}
			defer func() { <-sem }()
			if needHash {
				hash := p.resolveHash(ctx, items[i].fields, re)
				if hash != "" {
					hash = strings.ToLower(hash)
					items[i].res.InfoHash = hash
					items[i].res.Magnet = "magnet:?xt=urn:btih:" + hash +
						"&dn=" + url.QueryEscape(items[i].res.Title)
				}
			}
			if needBitrate {
				if br := p.fetchVideoBitrate(ctx, items[i].fields); br > 0 {
					items[i].res.VideoBitrateKbps = br
				}
			}
		}(i, needHash, needBitrate)
	}
	wg.Wait()
}

// resolveHashesAPI batch-resolves info hashes via the definition's ApiHashResolver
// — ONE request per chunk of ids to a JSON API returning {"result":{"<id>":
// "<40-hex-hash>"}} (RuTracker get_tor_hash). Builds a magnet from each hash.
// Rows it can't resolve are left for the per-row HashResolver fallback. Best-
// effort: any error just leaves rows unresolved (fallback handles them).
func (p *Provider) resolveHashesAPI(ctx context.Context, items []pendingRow, idx []int) {
	ar := p.def.Search.ApiHashResolver
	idField := ar.IDField
	if idField == "" {
		idField = "id"
	}
	chunk := ar.Chunk
	if chunk <= 0 {
		chunk = 100
	}
	idToItem := make(map[string]int)
	ids := make([]string, 0, len(idx))
	for _, i := range idx {
		if items[i].res.Magnet != "" {
			continue
		}
		id := items[i].fields[idField]
		if id == "" {
			continue
		}
		if _, dup := idToItem[id]; !dup {
			ids = append(ids, id)
			idToItem[id] = i
		}
	}
	for start := 0; start < len(ids); start += chunk {
		if ctx.Err() != nil {
			return
		}
		end := start + chunk
		if end > len(ids) {
			end = len(ids)
		}
		joined := strings.Join(ids[start:end], ",")
		u := strings.ReplaceAll(ar.URL, "{{ .IDs }}", joined)
		u = strings.ReplaceAll(u, "{{.IDs}}", joined)
		body, status, err := p.session.rawGet(ctx, u)
		if err != nil || status < 200 || status >= 300 {
			continue // эти id уйдут на per-row fallback
		}
		var resp struct {
			Result map[string]interface{} `json:"result"`
		}
		if json.Unmarshal(body, &resp) != nil {
			continue
		}
		for id, v := range resp.Result {
			hash, ok := v.(string)
			if !ok || len(hash) != 40 {
				continue
			}
			i, ok := idToItem[id]
			if !ok {
				continue
			}
			h := strings.ToLower(hash)
			items[i].res.InfoHash = h
			items[i].res.Magnet = "magnet:?xt=urn:btih:" + h +
				"&dn=" + url.QueryEscape(items[i].res.Title)
		}
	}
}

// fetchVideoBitrate reads the exact video bitrate (kbps) from the per-row detail
// page configured by the definition's BitrateResolver (e.g. Kinozal's
// details.php?id=N), or 0 on any failure / when no resolver is configured.
// Best-effort. Callers must only invoke this when BitrateResolver != nil so
// providers without one (RuTracker) never pay a wasted request.
func (p *Provider) fetchVideoBitrate(ctx context.Context, fields map[string]string) int {
	if p.def.Search.BitrateResolver == nil {
		return 0
	}
	pathTmpl, err := render(p.def.Search.BitrateResolver.Path, templateContext{Config: p.config, Fields: fields})
	if err != nil || pathTmpl == "" {
		return 0
	}
	du, err := p.session.resolve(pathTmpl)
	if err != nil {
		return 0
	}
	body, status, err := p.session.rawGet(ctx, du)
	if err != nil || status < 200 || status >= 300 {
		return 0
	}
	return parseVideoBitrate(string(body))
}

// resolveHash renders the resolver path against the row's fields, fetches it
// through the authenticated session, and extracts the hash via the pattern.
func (p *Provider) resolveHash(ctx context.Context, fields map[string]string, re *regexp.Regexp) string {
	pathTmpl, err := render(p.def.Search.HashResolver.Path, templateContext{Config: p.config, Fields: fields})
	if err != nil || pathTmpl == "" {
		return ""
	}
	resolved, err := p.session.resolve(pathTmpl)
	if err != nil {
		return ""
	}
	body, status, err := p.session.rawGet(ctx, resolved)
	if err != nil || status < 200 || status >= 300 {
		return ""
	}
	m := re.FindSubmatch(body)
	if len(m) < 2 {
		return ""
	}
	return string(m[1])
}

// buildSearchURL renders Search.Inputs and appends them as query parameters to
// the resolved search path. (Method "post" is parsed but search is GET-only for
// now; trackers we target use GET search.)
func (p *Provider) buildSearchURL(q indexers.Query) (string, error) {
	ctx := templateContext{Keywords: q.Text, Type: q.Type, Anim: q.Anim, Config: p.config}
	inputs, err := renderInputs(p.def.Search.Inputs, ctx)
	if err != nil {
		return "", err
	}
	// cp1251-only trackers (Kinozal) отдают пусто на UTF-8 query params; re-encode values
	// to the declared charset so url.Values.Encode percent-encodes them correctly.
	if enc := p.def.Search.Encoding; enc != "" {
		for k, v := range inputs {
			inputs[k] = transcodeQuery(v, enc)
		}
	}

	pathTmpl, err := render(p.def.Search.Path, ctx)
	if err != nil {
		return "", err
	}
	resolved, err := p.session.resolve(pathTmpl)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(resolved)
	if err != nil {
		return "", fmt.Errorf("cardigann: invalid search url: %w", err)
	}
	values := u.Query()
	for k, v := range inputs {
		if v == "" {
			continue // skip empty inputs (e.g. a category that doesn't apply)
		}
		values.Set(k, v)
	}
	u.RawQuery = values.Encode()
	return u.String(), nil
}

// rowToResult extracts every defined field from a single row and assembles a
// Result. A row with no title is dropped. A row may have an empty magnet here —
// when a HashResolver is configured it is filled in afterwards (resolveMagnets);
// rows still lacking a magnet at the end are dropped by Search.
func (p *Provider) rowToResult(row *Selection) (pendingRow, bool) {
	fields := make(map[string]string, len(p.def.Search.Fields))
	for name, f := range p.def.Search.Fields {
		if v, err := extractField(row, f); err == nil {
			fields[name] = v
		}
	}

	title := fields["title"]
	if title == "" {
		return pendingRow{}, false
	}

	magnet := firstNonEmpty(fields["magnet"], fields["download"])
	infoHash := strings.ToLower(fields["infohash"])
	if infoHash == "" {
		infoHash = indexers.InfoHashFromMagnet(magnet)
	}

	return pendingRow{
		res: indexers.Result{
			Title:       title,
			ID:          fields["id"],
			Indexer:     p.def.ID,
			InfoHash:    infoHash,
			Magnet:      magnet,
			SizeBytes:   parseSize(fields["size"]),
			Seeders:     atoiOr(fields["seeders"], 0),
			Leechers:    atoiOr(fields["leechers"], 0),
			PublishDate: parseDate(fields["date"]),
			Categories:  indexers.SplitCategories(fields["category"]),
		},
		fields: fields,
	}, true
}

// extractField reads a field's raw value (text or attribute) from the row, then
// runs the filter chain.
func extractField(row *Selection, f Field) (string, error) {
	sel := row
	if f.Selector != "" {
		sel = row.Find(f.Selector).First()
	}
	var raw string
	if f.Attribute != "" {
		raw = sel.AttrOr(f.Attribute, "")
	} else {
		raw = sel.Text()
	}
	// Many trackers separate the number and its unit with a non-breaking space
	// ("28.47&nbsp;GB", "&nbsp;4" seeders). Normalize nbsp → regular space so
	// parseSize/atoiOr (which strip regular spaces) parse it, and regexp filters
	// (\s) match. Harmless for attributes/titles.
	raw = strings.ReplaceAll(raw, "\u00a0", " ")
	return applyFilters(raw, f.Filters)
}

// transcodeQuery re-encodes s into the named charset's bytes (returned as a Go
// string of raw bytes) so url.Values.Encode percent-encodes them in that charset.
// For trackers requiring cp1251 query params. Unknown/failed charset → unchanged.
func transcodeQuery(s, enc string) string {
	switch strings.ToLower(strings.TrimSpace(enc)) {
	case "windows-1251", "cp1251":
		// ReplaceUnsupported: руны вне cp1251 (кандзи, спецсимволы аниме-
		// оригиналов) заменяются, а не валят транскод ЦЕЛИКОМ — иначе весь
		// запрос уходил в UTF-8 и трекер отдавал тихий ноль (тот же симптом,
		// что «Кинозал 0 результатов», AUDIT-2026-07-09 P6).
		if out, err := encoding.ReplaceUnsupported(charmap.Windows1251.NewEncoder()).String(s); err == nil {
			return out
		}
	}
	return s
}

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}
	return ""
}

func atoiOr(s string, def int) int {
	s = strings.TrimSpace(s)
	// Tolerate thousands separators trackers sometimes render ("1,234").
	s = strings.ReplaceAll(s, ",", "")
	s = strings.ReplaceAll(s, " ", "")
	if s == "" {
		return def
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return v
}

// parseDate accepts either an RFC3339 string (already normalized by a
// dateparse filter) or a raw tracker date that we best-effort parse here.
func parseDate(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t
	}
	for _, layout := range dateparseLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

// sizeUnits maps unit suffixes (incl. common Cyrillic forms) to byte multipliers.
// We treat KB/MB/GB as binary (1024) — trackers almost always mean MiB/GiB even
// when they print "MB", and over-reporting size is worse than under here.
var sizeUnits = []struct {
	suffix string
	mult   float64
}{
	{"tb", 1 << 40}, {"тб", 1 << 40},
	{"gb", 1 << 30}, {"гб", 1 << 30},
	{"mb", 1 << 20}, {"мб", 1 << 20},
	{"kb", 1 << 10}, {"кб", 1 << 10},
	{"b", 1}, {"б", 1},
}

// parseSize converts a human size string ("1.46 GB", "700 MB", "1 234 567")
// into bytes. Returns 0 when unparseable.
func parseSize(s string) int64 {
	s = strings.TrimSpace(strings.ToLower(s))
	if s == "" {
		return 0
	}
	// Normalize decimal comma and strip grouping spaces from the number part.
	for _, u := range sizeUnits {
		if strings.HasSuffix(s, u.suffix) {
			num := strings.TrimSpace(strings.TrimSuffix(s, u.suffix))
			num = strings.ReplaceAll(num, ",", ".")
			num = strings.ReplaceAll(num, " ", "")
			if f, err := strconv.ParseFloat(num, 64); err == nil {
				return int64(f * u.mult)
			}
			return 0
		}
	}
	// No unit: assume raw byte count, tolerating separators.
	digits := strings.NewReplacer(",", "", " ", "", ".", "").Replace(s)
	if v, err := strconv.ParseInt(digits, 10, 64); err == nil {
		return v
	}
	return 0
}
