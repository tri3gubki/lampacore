// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

// home.go — серверная агрегация ленты Главной (P1 интеграции). Вместо ~34 запросов
// TMDB с клиента: GET /api/v1/home?lang= собирает строки на сервере (discover по
// рынкам US/RU/GB/FR/DE, merge/dedup/sort), кэширует и прогревает фоном. Клиент шлёт
// 1 запрос. Иконки строк навешивает фронт по key. Порт marketMerge из tmdb.js.
package controller

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tri3gubki/palinkacore/internal/api"
	"github.com/tri3gubki/palinkacore/internal/metadata/tmdb"
)

const (
	homeQueryTTL    = 2 * time.Hour // TTL кэша отдельных discover-ответов
	homeFeedTTL     = 2 * time.Hour // как долго отдаём собранную ленту без рефреша
	homePrewarmEach = 90 * time.Minute
	defaultHomeLang = "ru"
	homeRowLimit    = 40
	popularRowLimit = 100 // «Популярное» — длинная лента из многих топов
	popularMinVotes = 100 // отсечка мусора: Trakt/trending тащат 1-голосные тайтлы
	homeRowFloor    = 10  // строка тоньше этого = сборка деградировала → не кэшировать
)

var homeRegions = []string{"US", "RU", "GB", "FR", "DE"}

// majorRegions — те же рынки, что homeRegions, набором (для movieOnline-проверки
// доступности trending/trakt: цифровой/прокатный релиз ищем только в них).
var majorRegions = map[string]bool{"US": true, "RU": true, "GB": true, "FR": true, "DE": true}

// nicheVoteFloor — региональный фильтр Главной: тайтл на «нишевом» языке
// (индийские, тайский и т.п.) остаётся в ленте, ТОЛЬКО если набрал мировой
// интерес (vote_count >= порога). Мировой хит (RRR ~13k оценок) проходит,
// локально-популярный (пара сотен) — отсекается. По вкусу владельца.
const nicheVoteFloor = 1000

var nicheLangs = map[string]bool{
	"hi": true, "ta": true, "te": true, "ml": true, "kn": true,
	"bn": true, "mr": true, "pa": true, "gu": true, "or": true, // Индия
	"th": true,              // Таиланд
	"tl": true, "ceb": true, // Филиппины
	"id": true, "ms": true, // Индонезия/Малайзия
	"vi": true, // Вьетнам
}

// keepHomeCard — пускать ли карточку в ленту. Режет: не кино/сериал (trending
// отдаёт ещё и persons), без постера, и «региональный трэш» (нишевый язык при
// низком мировом интересе).
func keepHomeCard(card map[string]any) bool {
	if mt := mapStr(card["media_type"]); mt != "" && mt != "movie" && mt != "tv" {
		return false
	}
	if mapStr(card["poster_path"]) == "" {
		return false
	}
	if nicheLangs[mapStr(card["original_language"])] && mapNum(card, "vote_count") < nicheVoteFloor {
		return false
	}
	return true
}

// --- TMDB-клиент (ключ из env, ленивая инициализация) ---
var (
	homeTMDBOnce sync.Once
	homeTMDB     *tmdb.Client
)

func getHomeTMDB() *tmdb.Client {
	homeTMDBOnce.Do(func() { homeTMDB = tmdb.New(os.Getenv("PALINKACORE_TMDB_API_KEY")) })
	return homeTMDB
}

// --- кэш собранной ленты per-lang + прогрев ---
type homeFeedEntry struct {
	data feedResponse
	exp  time.Time
}

var (
	homeCacheMu     sync.Mutex
	homeCache       = map[string]homeFeedEntry{}
	homePrewarmOnce sync.Once
)

// normalizeHomeLang сводит язык к первичному сабтегу BCP-47 в нижнем регистре
// («ru-RU»→«ru»). Фронт шлёт краткий код, прогрев ходил с полным — без
// нормализации это два разных ключа кэша, и прогретым оказывался НЕ тот,
// который видит пользователь (авария 2026-07-03: юзеру достался холодный
// «ru», прогрет был только «ru-RU»).
func normalizeHomeLang(lang string) string {
	lang = strings.TrimSpace(lang)
	if lang == "" {
		lang = defaultHomeLang
	}
	if i := strings.IndexAny(lang, "-_"); i > 0 {
		lang = lang[:i]
	}
	return strings.ToLower(lang)
}

// homeStaleGrace — сколько протухшая лента ещё живёт в кеше. Протухшее тут
// НЕ мусор: handleHome отдаёт старую ленту и рефрешит фоном
// (stale-while-revalidate), поэтому удалять прямо по exp нельзя. Но каждый
// уникальный ?lang= создаёт запись — без чистки мусорные языки жили вечно.
const homeStaleGrace = 24 * time.Hour

// sweepHomeCacheLocked удаляет записи, протухшие дольше homeStaleGrace назад.
// Зовётся под homeCacheMu при каждой вставке.
func sweepHomeCacheLocked(now time.Time) {
	for k, e := range homeCache {
		if now.After(e.exp.Add(homeStaleGrace)) {
			delete(homeCache, k)
		}
	}
}

// invalidateHomeCache сбрасывает собранную ленту всех языков. Зовётся при
// смене Trakt-ключа в настройках: подмес сигналов должен заработать сразу,
// а не когда истечёт TTL старой ленты.
func invalidateHomeCache() {
	homeCacheMu.Lock()
	homeCache = map[string]homeFeedEntry{}
	homeCacheMu.Unlock()
}

type feedRow struct {
	Key   string           `json:"key"`
	Title string           `json:"title"`
	Items []map[string]any `json:"items"`
}

type feedResponse struct {
	Rows []feedRow `json:"rows"`
}

// feedSource — один discover/list-запрос для строки.
type feedSource struct {
	path  string
	q     url.Values
	media string // "movie" | "tv" — проставляем в карточку media_type
}

// startHomePrewarm однократно запускает фоновый прогрев дефолтного языка
// (чтобы клиент всегда получал тёплую ленту). Маршрут /api/v1/home регистрирует
// сгенерированный OpenAPI-сервер; прогрев зовётся из buildRouter.
func (c *Controller) startHomePrewarm() {
	homePrewarmOnce.Do(func() {
		if !getHomeTMDB().Configured() {
			return
		}
		go c.homePrewarmLoop()
	})
}
func (c *Controller) homePrewarmLoop() {
	c.buildAndCacheHome(defaultHomeLang) // начальный прогрев
	t := time.NewTicker(homePrewarmEach)
	defer t.Stop()
	for range t.C {
		c.buildAndCacheHome(defaultHomeLang)
	}
}

// homeBuilds — слияние конкурентных сборок одного языка (свой мини-singleflight):
// пока одна сборка идёт, остальные запросы ждут её результат, а не запускают
// свой фан-аут в TMDB.
type homeBuild struct {
	done chan struct{}
	feed feedResponse
}

var (
	homeBuildMu sync.Mutex
	homeBuilds  = map[string]*homeBuild{}
)

// buildAndCacheHome собирает ленту с ФОНОВЫМ контекстом (обрыв клиентского
// соединения сборку не убивает — авария 2026-07-03: браузер оборвал холодную
// сборку, огрызок из 1 строки закэшировался на 2 часа) и кэширует ТОЛЬКО
// полную ленту. Неполная отдаётся запросившему, но в кэш не пишется — и не
// затирает старую полную (stale-while-revalidate останется на старой).
func (c *Controller) buildAndCacheHome(lang string) feedResponse {
	homeBuildMu.Lock()
	if b, ok := homeBuilds[lang]; ok {
		homeBuildMu.Unlock()
		<-b.done
		return b.feed
	}
	b := &homeBuild{done: make(chan struct{})}
	homeBuilds[lang] = b
	homeBuildMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	feed, complete := c.buildHomeFeed(ctx, lang)
	cancel()

	if complete {
		entry := homeFeedEntry{data: feed, exp: time.Now().Add(homeFeedTTL)}
		homeCacheMu.Lock()
		sweepHomeCacheLocked(time.Now())
		homeCache[lang] = entry
		homeCacheMu.Unlock()
		// Тёплый старт: полная лента переживает рестарт (BBolt). Best-effort —
		// сбой персиста не мешает отдаче из памяти.
		c.persistHomeFeed(lang, entry)
	} else {
		slog.Warn("home: сборка ленты неполная, отдаю без кэширования", "lang", lang, "rows", len(feed.Rows))
	}

	b.feed = feed
	homeBuildMu.Lock()
	delete(homeBuilds, lang)
	homeBuildMu.Unlock()
	close(b.done)
	return feed
}

func (c *Controller) handleHome(w http.ResponseWriter, r *http.Request) {
	if !getHomeTMDB().Configured() {
		api.HTTPError(w, "tmdb api key not configured", http.StatusServiceUnavailable)
		return
	}
	lang := normalizeHomeLang(r.URL.Query().Get("lang"))

	// Свежесть проверяем под локом, одним атомом с чтением (e — копия значения).
	homeCacheMu.Lock()
	e, ok := homeCache[lang]
	fresh := ok && time.Now().Before(e.exp)
	homeCacheMu.Unlock()

	// Памяти нет (рестарт) → тёплый старт из BBolt: даже протухшая лента
	// отдаётся мгновенно, рефреш уходит в фон (stale-while-revalidate).
	if !ok {
		if pe, pok := c.loadPersistedHomeFeed(lang); pok {
			homeCacheMu.Lock()
			if _, exists := homeCache[lang]; !exists {
				homeCache[lang] = pe
			}
			e, ok = homeCache[lang], true
			fresh = time.Now().Before(e.exp)
			homeCacheMu.Unlock()
		}
	}

	if fresh {
		writeJSON(w, e.data) // тёплое
		return
	}
	if ok {
		go c.buildAndCacheHome(lang) // протухло → отдаём старое, рефрешим фоном
		writeJSON(w, e.data)
		return
	}

	// холодный кэш для этого языка — собираем синхронно (фоновый контекст,
	// конкурентные запросы сливаются в одну сборку).
	writeJSON(w, c.buildAndCacheHome(lang))
}

// --- персист ленты (тёплый старт после рестарта) ---

const homePersistKeyPrefix = "home_feed:"

type persistedHomeFeed struct {
	Data feedResponse `json:"data"`
	Exp  time.Time    `json:"exp"`
}

func (c *Controller) persistHomeFeed(lang string, e homeFeedEntry) {
	b, err := json.Marshal(persistedHomeFeed{Data: e.data, Exp: e.exp})
	if err != nil {
		return
	}
	if err := c.db.SetServerCache(homePersistKeyPrefix+lang, b); err != nil {
		slog.Warn("home: персист ленты не удался", "lang", lang, "err", err)
	}
}

// loadPersistedHomeFeed возвращает сохранённую ленту, даже протухшую (решение
// о рефреше принимает handleHome), но не старше homeFeedTTL+homeStaleGrace.
func (c *Controller) loadPersistedHomeFeed(lang string) (homeFeedEntry, bool) {
	raw, err := c.db.GetServerCache(homePersistKeyPrefix + lang)
	if err != nil {
		return homeFeedEntry{}, false
	}
	var p persistedHomeFeed
	if json.Unmarshal(raw, &p) != nil || len(p.Data.Rows) == 0 {
		return homeFeedEntry{}, false
	}
	if time.Now().After(p.Exp.Add(homeStaleGrace)) {
		return homeFeedEntry{}, false // слишком давнее — лучше честная сборка
	}
	return homeFeedEntry{data: p.Data, exp: p.Exp}, true
}

// buildHomeFeed собирает все строки ленты. Рынки US/RU/GB/FR/DE: фильмы по region+
// release_type (кино/цифра), сериалы по watch_region+стримингам — попадает только
// реально вышедшее/доступное на этих рынках (без глобального трэша).
// Второй результат — полнота: годна ли лента для кэша (см. assembleHomeFeed).
func (c *Controller) buildHomeFeed(ctx context.Context, lang string) (feedResponse, bool) {
	now := time.Now()
	iso := func(t time.Time) string { return t.Format("2006-01-02") }
	monAgo := func(n int) string { return iso(now.AddDate(0, -n, 0)) }
	nowISO := iso(now)

	base := func(media, region, sortBy string) url.Values {
		q := url.Values{}
		q.Set("language", lang)
		q.Set("sort_by", sortBy)
		if media == "movie" {
			q.Set("region", region)
			q.Set("with_release_type", "4|5") // ТОЛЬКО цифра/диск = доступно онлайн (не «только в кино»)
		} else {
			q.Set("watch_region", region)
			q.Set("with_watch_monetization_types", "flatrate|free|ads|rent|buy")
		}
		return q
	}

	// nowSrc — discover-популярность за ~12 мес (сигнал «год» для «Популярного»).
	// Отдельные строки-разделы с кликабельным заголовком: movieSrc (Фильмы),
	// seriesSrc (Сериалы), cartoonSrc (Мультфильмы = мульт-кино + мультсериалы, genre 16).
	var nowSrc, movieSrc, seriesSrc, cartoonSrc []feedSource
	for _, rg := range homeRegions {
		mq := base("movie", rg, "popularity.desc")
		mq.Set("vote_count.gte", "300")
		mq.Set("release_date.gte", monAgo(12))
		mq.Set("release_date.lte", nowISO)
		tq := base("tv", rg, "popularity.desc")
		tq.Set("vote_count.gte", "300")
		tq.Set("first_air_date.gte", monAgo(12))
		nowSrc = append(nowSrc, feedSource{"discover/movie", mq, "movie"}, feedSource{"discover/tv", tq, "tv"})
		movieSrc = append(movieSrc, feedSource{"discover/movie", mq, "movie"})
		seriesSrc = append(seriesSrc, feedSource{"discover/tv", tq, "tv"})

		// Мультфильмы + мультсериалы: анимация (genre 16), кино и сериалы, ~3 года.
		cmq := base("movie", rg, "popularity.desc")
		cmq.Set("with_genres", "16")
		cmq.Set("vote_count.gte", "80")
		cmq.Set("release_date.gte", monAgo(36))
		cmq.Set("release_date.lte", nowISO)
		ctq := base("tv", rg, "popularity.desc")
		ctq.Set("with_genres", "16")
		ctq.Set("vote_count.gte", "80")
		ctq.Set("first_air_date.gte", monAgo(36))
		cartoonSrc = append(cartoonSrc, feedSource{"discover/movie", cmq, "movie"}, feedSource{"discover/tv", ctq, "tv"})
	}

	// Аниме — animation + origin JP, ~18 мес
	am := url.Values{}
	am.Set("language", lang)
	am.Set("sort_by", "popularity.desc")
	am.Set("with_genres", "16")
	am.Set("with_origin_country", "JP")
	am.Set("vote_count.gte", "100")
	am.Set("release_date.gte", monAgo(18))
	at := url.Values{}
	at.Set("language", lang)
	at.Set("sort_by", "popularity.desc")
	at.Set("with_genres", "16")
	at.Set("with_origin_country", "JP")
	at.Set("vote_count.gte", "100")
	at.Set("first_air_date.gte", monAgo(18))
	animeSrc := []feedSource{{"discover/tv", at, "tv"}, {"discover/movie", am, "movie"}}

	// Категории — «умные подборки» того же класса, что Популярное (blend:
	// тренды+Trakt+discover со свежестью), в рамках своей категории.
	candidates := []feedRow{
		{Key: "popular", Title: "Популярное", Items: c.buildPopularFeed(ctx, lang, nowSrc)},
		{Key: "movies", Title: "Фильмы", Items: c.buildMoviesFeed(ctx, lang, movieSrc)},
		{Key: "series", Title: "Сериалы", Items: c.buildSeriesFeed(ctx, lang, seriesSrc)},
		{Key: "cartoons", Title: "Мультфильмы", Items: c.buildCartoonsFeed(ctx, lang, cartoonSrc)},
		{Key: "anime", Title: "Аниме", Items: c.buildAnimeFeed(ctx, lang, animeSrc)},
	}

	return assembleHomeFeed(candidates, ctx.Err())
}

// assembleHomeFeed складывает непустые строки в ответ и решает, полна ли лента:
// контекст не отменён и КАЖДАЯ строка набрала хотя бы homeRowFloor карточек.
// Пустая/тонкая строка = TMDB недоответил → лента отдаётся, но кэшу не годна.
func assembleHomeFeed(candidates []feedRow, ctxErr error) (feedResponse, bool) {
	out := feedResponse{}
	complete := ctxErr == nil
	for _, row := range candidates {
		if len(row.Items) < homeRowFloor {
			complete = false
		}
		if len(row.Items) > 0 {
			out.Rows = append(out.Rows, row)
		}
	}
	return out, complete
}

// mergeFeed тянет источники строки параллельно, дедупит по media_type+id, сортирует,
// отдаёт топ-N. Карточки — TMDB-объекты «как есть» (+ media_type), фронт рендерит их.
func (c *Controller) mergeFeed(ctx context.Context, sources []feedSource, sortBy string) []map[string]any {
	cl := getHomeTMDB()
	lists := make([][]map[string]any, len(sources))

	var wg sync.WaitGroup
	for i, s := range sources {
		wg.Add(1)
		go func(i int, s feedSource) {
			defer wg.Done()
			raw, err := cl.Fetch(ctx, s.path, s.q, homeQueryTTL)
			if err != nil {
				return
			}
			var parsed struct {
				Results []map[string]any `json:"results"`
			}
			if json.Unmarshal(raw, &parsed) != nil {
				return
			}
			for _, card := range parsed.Results {
				if card != nil && s.media != "" {
					card["media_type"] = s.media
				}
			}
			lists[i] = parsed.Results
		}(i, s)
	}
	wg.Wait()

	seen := map[string]bool{}
	var all []map[string]any
	for _, lst := range lists {
		for _, card := range lst {
			if card == nil {
				continue
			}
			id, ok := card["id"]
			if !ok {
				continue
			}
			key := mapStr(card["media_type"]) + ":" + mapStr(id)
			if seen[key] {
				continue
			}
			seen[key] = true
			all = append(all, card)
		}
	}

	// региональный/мусорный фильтр (нишевый язык без мирового интереса, без постера, persons)
	filtered := make([]map[string]any, 0, len(all))
	for _, card := range all {
		if keepHomeCard(card) {
			filtered = append(filtered, card)
		}
	}
	all = filtered

	sort.SliceStable(all, func(a, b int) bool {
		switch sortBy {
		case "vote":
			return mapNum(all[a], "vote_average") > mapNum(all[b], "vote_average")
		case "date":
			return cardDate(all[a]) > cardDate(all[b])
		default:
			return mapNum(all[a], "popularity") > mapNum(all[b], "popularity")
		}
	})

	if len(all) > homeRowLimit {
		all = all[:homeRowLimit]
	}
	return all
}

// movieOnline решает, доступен ли фильм онлайн (а не «только в кино»): есть
// цифровой/диск-релиз (type 4/5) с датой <= сейчас, ЛИБО театральный релиз (type
// 2/3) старше 90 дней (за окном проката онлайн уже есть), ЛИБО — если у TMDB нет
// release_dates — первичная дата карточки старше 90 дней (запасной критерий).
func movieOnline(ctx context.Context, cl *tmdb.Client, id string) bool {
	raw, err := cl.Fetch(ctx, "movie/"+id+"/release_dates", url.Values{}, homeQueryTTL)
	if err != nil {
		return false
	}
	var rd struct {
		Results []struct {
			Iso          string `json:"iso_3166_1"`
			ReleaseDates []struct {
				Type int    `json:"type"`
				Date string `json:"release_date"`
			} `json:"release_dates"`
		} `json:"results"`
	}
	if json.Unmarshal(raw, &rd) != nil {
		return false
	}
	nowISO := time.Now().Format("2006-01-02")
	// Доступно онлайн = есть ЦИФРОВОЙ/ДИСК-релиз (type 4/5) с датой <= сейчас в
	// крупном рынке US/RU/GB/FR/DE. Ровно как discover-фильтр with_release_type=4|5
	// + region. Прокат (type 2/3) доступностью НЕ считаем — «только в кино» режем,
	// без допущений про длину прокатного окна (у тентполов оно длинное).
	for _, ctry := range rd.Results {
		if !majorRegions[ctry.Iso] {
			continue
		}
		for _, r := range ctry.ReleaseDates {
			if r.Type != 4 && r.Type != 5 {
				continue
			}
			d := r.Date
			if len(d) >= 10 {
				d = d[:10]
			}
			if d != "" && d <= nowISO {
				return true
			}
		}
	}
	return false
}

// ===== «Умные подборки» (blend): единый механизм Популярного и категорий =====
//
// Лента собирается из МНОГИХ топов с разной свежестью (вес): сегодня(5) →
// неделя(4) → месяц(3) → год(2). Источники: TMDB trending, Trakt
// (trending/watched/collected по периодам), TMDB discover-популярность за
// период. Балл тайтла = Σ по спискам, где он есть, (вес × позиционный_вклад).
// Свежее+консенсус → в начало. Дедуп, категорийный фильтр keep, фильтр
// доступности онлайн, топ-limit. Категорийные ленты (Фильмы/Сериалы/
// Мультфильмы/Аниме) — тот же механизм с ограничением своей категории
// (владелец, 2026-07-04: «подборки как в популярном, но своя категория»).

type blendTrend struct {
	path  string // trending/movie/day, trending/all/week, ...
	media string // "movie"|"tv"|"" (mixed — media_type из карточки)
	w     float64
	page2 bool // добрать вторую страницу тем же весом (длина ленты)
}

type blendTrakt struct {
	path  string // /movies/trending, /shows/watched/weekly, ...
	media string
	w     float64
}

type blendSpec struct {
	trends   []blendTrend
	trakt    []blendTrakt
	discover []feedSource              // годовая discover-популярность (vetted, вес 2)
	keep     func(map[string]any) bool // категорийный фильтр (nil = без)
	limit    int
	probeMax int // потолок пула перед дорогой проверкой доступности
}

// hasGenreID: в карточке TMDB genre_ids — массив чисел (float64 из JSON).
func hasGenreID(card map[string]any, id float64) bool {
	arr, ok := card["genre_ids"].([]any)
	if !ok {
		return false
	}
	for _, g := range arr {
		if n, ok := g.(float64); ok && n == id {
			return true
		}
	}
	return false
}

func (c *Controller) buildBlendFeed(ctx context.Context, lang string, spec blendSpec) []map[string]any {
	cl := getHomeTMDB()
	type sig struct {
		w    float64
		keys []string // media:id в порядке ранга источника (топ — первым)
	}
	var signals []sig
	cards := map[string]map[string]any{}
	vetted := map[string]bool{} // пришли из discover (уже digital-only) → доступность не перепроверяем
	langQ := func() url.Values { q := url.Values{}; q.Set("language", lang); return q }

	setCard := func(k string, cd map[string]any) {
		if cd != nil {
			if _, ok := cards[k]; !ok {
				cards[k] = cd
			}
		}
	}
	// один список TMDB-карточек → один сигнал (категорийный keep — сразу здесь)
	addCards := func(list []map[string]any, w float64, media string, markVetted bool) {
		s := sig{w: w}
		for _, cd := range list {
			if cd == nil {
				continue
			}
			if media != "" {
				cd["media_type"] = media
			}
			mt := mapStr(cd["media_type"])
			id := mapStr(cd["id"])
			if (mt != "movie" && mt != "tv") || id == "" {
				continue
			}
			if spec.keep != nil && !spec.keep(cd) {
				continue
			}
			k := mt + ":" + id
			setCard(k, cd)
			if markVetted {
				vetted[k] = true
			}
			s.keys = append(s.keys, k)
		}
		signals = append(signals, s)
	}
	fetchList := func(path string, q url.Values) []map[string]any {
		raw, err := cl.Fetch(ctx, path, q, homeQueryTTL)
		if err != nil {
			return nil
		}
		var parsed struct {
			Results []map[string]any `json:"results"`
		}
		if json.Unmarshal(raw, &parsed) != nil {
			return nil
		}
		return parsed.Results
	}

	// ===== СИГНАЛЫ =====
	for _, t := range spec.trends {
		addCards(fetchList(t.path, langQ()), t.w, t.media, false)
		if t.page2 {
			q2 := langQ()
			q2.Set("page", "2")
			addCards(fetchList(t.path, q2), t.w, t.media, false)
		}
	}
	for _, tr := range spec.trakt {
		s := sig{w: tr.w}
		for _, r := range c.fetchTraktRefs(ctx, tr.path, tr.media) {
			s.keys = append(s.keys, r.media+":"+strconv.Itoa(r.tmdbID))
		}
		signals = append(signals, s)
	}
	if len(spec.discover) > 0 {
		addCards(c.mergeFeed(ctx, spec.discover, "popularity"), 2, "", true)
	}

	// дозагрузка TMDB-карточек для id из Trakt, которых нет среди полученных
	var missing []string
	seen := map[string]bool{}
	for _, s := range signals {
		for _, k := range s.keys {
			if _, ok := cards[k]; !ok && !seen[k] {
				seen[k] = true
				missing = append(missing, k)
			}
		}
	}
	if len(missing) > 0 {
		got := make([]map[string]any, len(missing))
		sem := make(chan struct{}, 8)
		var wg sync.WaitGroup
		for i, k := range missing {
			parts := strings.SplitN(k, ":", 2)
			if len(parts) != 2 {
				continue
			}
			wg.Add(1)
			sem <- struct{}{}
			go func(i int, media, id string) {
				defer wg.Done()
				defer func() { <-sem }()
				raw, err := cl.Fetch(ctx, media+"/"+id, langQ(), homeQueryTTL)
				if err != nil {
					return
				}
				var cd map[string]any
				if json.Unmarshal(raw, &cd) == nil && cd != nil {
					cd["media_type"] = media
					got[i] = cd
				}
			}(i, parts[0], parts[1])
		}
		wg.Wait()
		for i, k := range missing {
			if got[i] != nil {
				// keep-фильтр и для дозагруженных (у trakt-рефов жанры видны
				// только после дозагрузки карточки; у детальной карточки жанры
				// в genres[].id — приведём к genre_ids для единого keep).
				cd := got[i]
				if _, ok := cd["genre_ids"]; !ok {
					if gs, ok := cd["genres"].([]any); ok {
						ids := make([]any, 0, len(gs))
						for _, g := range gs {
							if gm, ok := g.(map[string]any); ok {
								ids = append(ids, gm["id"])
							}
						}
						cd["genre_ids"] = ids
					}
				}
				if spec.keep != nil && !spec.keep(cd) {
					continue
				}
				cards[k] = cd
			}
		}
	}

	// ===== скоринг: Σ вес×(позиционный вклад) =====
	score := map[string]float64{}
	for _, s := range signals {
		n := len(s.keys)
		if n == 0 {
			continue
		}
		for p, k := range s.keys {
			score[k] += s.w * (1 - float64(p)/float64(n))
		}
	}

	// кандидаты (есть карточка + keepHomeCard + не мусор по голосам), сортировка по баллу
	var keys []string
	for k := range score {
		cd := cards[k]
		if cd == nil || !keepHomeCard(cd) {
			continue
		}
		if mapNum(cd, "vote_count") < popularMinVotes {
			continue // 1-2 голоса = безвестное (китайский сериал на 1 оценку и т.п.)
		}
		keys = append(keys, k)
	}
	sort.SliceStable(keys, func(i, j int) bool { return score[keys[i]] > score[keys[j]] })
	probeMax := spec.probeMax
	if probeMax <= 0 {
		probeMax = 160
	}
	if len(keys) > probeMax {
		keys = keys[:probeMax]
	}

	// фильтр доступности: сериал — first_air_date<=сейчас; фильм — movieOnline (vetted пропускаем)
	nowISO := time.Now().Format("2006-01-02")
	keep := make([]bool, len(keys))
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for i, k := range keys {
		cd := cards[k]
		mt := mapStr(cd["media_type"])
		if mt == "tv" {
			fa := mapStr(cd["first_air_date"])
			if len(fa) >= 10 {
				fa = fa[:10]
			}
			keep[i] = fa != "" && fa <= nowISO
			continue
		}
		if vetted[k] {
			keep[i] = true
			continue
		}
		id := mapStr(cd["id"])
		if id == "" {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, id string) {
			defer wg.Done()
			defer func() { <-sem }()
			keep[i] = movieOnline(ctx, cl, id)
		}(i, id)
	}
	wg.Wait()

	out := make([]map[string]any, 0, len(keys))
	for i, k := range keys {
		if keep[i] {
			out = append(out, cards[k])
		}
	}
	limit := spec.limit
	if limit <= 0 {
		limit = homeRowLimit
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// buildPopularFeed — «Популярное»: полный микс movie+tv (спека без keep).
func (c *Controller) buildPopularFeed(ctx context.Context, lang string, nowSrc []feedSource) []map[string]any {
	return c.buildBlendFeed(ctx, lang, blendSpec{
		trends: []blendTrend{
			{path: "trending/all/day", w: 5},
			{path: "trending/all/week", w: 4, page2: true},
		},
		trakt: []blendTrakt{
			{path: "/movies/trending", media: "movie", w: 5},
			{path: "/shows/trending", media: "tv", w: 5},
			{path: "/movies/watched/weekly", media: "movie", w: 4},
			{path: "/shows/watched/weekly", media: "tv", w: 4},
			{path: "/movies/collected/weekly", media: "movie", w: 4},
			{path: "/shows/collected/weekly", media: "tv", w: 4},
			{path: "/movies/watched/monthly", media: "movie", w: 3},
			{path: "/shows/watched/monthly", media: "tv", w: 3},
		},
		discover: nowSrc,
		limit:    popularRowLimit,
	})
}

// categoryRowLimit — длина категорийных умных подборок.
const categoryRowLimit = 60

// buildMoviesFeed / buildSeriesFeed — категорийные варианты Популярного:
// свои trending/trakt-источники + свой discover, keep по media_type.
func (c *Controller) buildMoviesFeed(ctx context.Context, lang string, discover []feedSource) []map[string]any {
	return c.buildBlendFeed(ctx, lang, blendSpec{
		trends: []blendTrend{
			{path: "trending/movie/day", media: "movie", w: 5},
			{path: "trending/movie/week", media: "movie", w: 4, page2: true},
		},
		trakt: []blendTrakt{
			{path: "/movies/trending", media: "movie", w: 5},
			{path: "/movies/watched/weekly", media: "movie", w: 4},
			{path: "/movies/collected/weekly", media: "movie", w: 4},
			{path: "/movies/watched/monthly", media: "movie", w: 3},
		},
		discover: discover,
		keep:     func(cd map[string]any) bool { return mapStr(cd["media_type"]) == "movie" },
		limit:    categoryRowLimit,
		probeMax: 100,
	})
}

func (c *Controller) buildSeriesFeed(ctx context.Context, lang string, discover []feedSource) []map[string]any {
	return c.buildBlendFeed(ctx, lang, blendSpec{
		trends: []blendTrend{
			{path: "trending/tv/day", media: "tv", w: 5},
			{path: "trending/tv/week", media: "tv", w: 4, page2: true},
		},
		trakt: []blendTrakt{
			{path: "/shows/trending", media: "tv", w: 5},
			{path: "/shows/watched/weekly", media: "tv", w: 4},
			{path: "/shows/collected/weekly", media: "tv", w: 4},
			{path: "/shows/watched/monthly", media: "tv", w: 3},
		},
		discover: discover,
		keep:     func(cd map[string]any) bool { return mapStr(cd["media_type"]) == "tv" },
		limit:    categoryRowLimit,
		probeMax: 100,
	})
}

// Мультфильмы/Аниме: у trending нет жанрового среза — берём общий тренд и
// фильтруем keep'ом (жанр 16; аниме — ещё и японский оригинал). Trakt без
// жанров до дозагрузки — не используем (discover-сигнал компенсирует).
func (c *Controller) buildCartoonsFeed(ctx context.Context, lang string, discover []feedSource) []map[string]any {
	return c.buildBlendFeed(ctx, lang, blendSpec{
		trends: []blendTrend{
			{path: "trending/all/day", w: 5},
			{path: "trending/all/week", w: 4, page2: true},
		},
		discover: discover,
		keep:     func(cd map[string]any) bool { return hasGenreID(cd, 16) },
		limit:    categoryRowLimit,
		probeMax: 100,
	})
}

func (c *Controller) buildAnimeFeed(ctx context.Context, lang string, discover []feedSource) []map[string]any {
	return c.buildBlendFeed(ctx, lang, blendSpec{
		trends: []blendTrend{
			{path: "trending/all/day", w: 5},
			{path: "trending/all/week", w: 4, page2: true},
		},
		discover: discover,
		keep: func(cd map[string]any) bool {
			return hasGenreID(cd, 16) && mapStr(cd["original_language"]) == "ja"
		},
		limit:    categoryRowLimit,
		probeMax: 100,
	})
}

func mapNum(m map[string]any, k string) float64 {
	if v, ok := m[k].(float64); ok {
		return v
	}
	return 0
}

func mapStr(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	default:
		return ""
	}
}

func cardDate(m map[string]any) string {
	if s, ok := m["release_date"].(string); ok && s != "" {
		return s
	}
	if s, ok := m["first_air_date"].(string); ok && s != "" {
		return s
	}
	return ""
}
