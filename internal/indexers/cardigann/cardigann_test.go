// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package cardigann

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/tri3gubki/palinkacore/internal/indexers"
)

// testDef is a self-contained definition exercising the engine end-to-end
// against the fixture server below. It does not depend on RuTracker markup.
const testDef = `
id: testtracker
name: TestTracker
links:
  - %BASE%
login:
  method: form
  path: /login.php
  inputs:
    username: "{{ .Config.username }}"
    password: "{{ .Config.password }}"
  test:
    path: /index.php
    selector: a.logout
  error:
    selector: .login-error
search:
  path: /tracker.php
  method: get
  inputs:
    nm: "{{ .Keywords }}"
  rows: tr.result
  fields:
    title:
      selector: a.title
    download:
      selector: a.dl
      attribute: href
    seeders:
      selector: td.seeds
    leechers:
      selector: td.leech
    size:
      selector: td.size
    date:
      selector: td.date
      filters:
        - name: dateparse
`

const loginPageHTML = `<html><body>
<form action="/login.php" method="post">
  <input name="username"><input name="password"><input type="submit">
</form>
</body></html>`

const loggedOutIndex = `<html><body><a href="/login.php">войти</a></body></html>`
const loggedInIndex = `<html><body><a class="logout" href="/logout.php">выход</a></body></html>`

const searchResultsHTML = `<html><body>
<table>
  <tr class="result">
    <td><a class="title" href="/viewtopic.php?t=1">Dune Part Two 2024 2160p</a></td>
    <td><a class="dl" href="magnet:?xt=urn:btih:08ADA5A7A6183AAE1E09D831DF6748D566095A10&amp;dn=Dune">DL</a></td>
    <td class="seeds">150</td>
    <td class="leech">12</td>
    <td class="size">5.0 GB</td>
    <td class="date">2026-05-15 12:30:00</td>
  </tr>
  <tr class="result">
    <td><a class="title" href="/viewtopic.php?t=2">Dune 2021 1080p</a></td>
    <td><a class="dl" href="magnet:?xt=urn:btih:AABBCCDDEEFF00112233445566778899AABBCCDD">DL</a></td>
    <td class="seeds">40</td>
    <td class="leech">3</td>
    <td class="size">2.0 GB</td>
    <td class="date">2026-05-10 09:00:00</td>
  </tr>
</table>
</body></html>`

// fixtureServer simulates a private tracker: it requires a session cookie set by
// a successful login POST before search/index return the logged-in pages.
type fixtureServer struct {
	loginPageHits atomic.Int32
	loginPosts    atomic.Int32
	indexHits     atomic.Int32 // GET /index.php = login.test (session liveness check)
	gotUser       atomic.Value // string
	gotPass       atomic.Value
	searchNM      atomic.Value
}

func (f *fixtureServer) handler() http.Handler {
	const sessionCookie = "sid=valid-session"
	authed := func(r *http.Request) bool {
		c, err := r.Cookie("sid")
		return err == nil && c.Value == "valid-session"
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/login.php", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			f.loginPageHits.Add(1)
			_, _ = w.Write([]byte(loginPageHTML))
			return
		}
		// POST: validate creds.
		f.loginPosts.Add(1)
		_ = r.ParseForm()
		f.gotUser.Store(r.PostFormValue("username"))
		f.gotPass.Store(r.PostFormValue("password"))
		if r.PostFormValue("username") == "alice" && r.PostFormValue("password") == "s3cret" {
			http.SetCookie(w, &http.Cookie{Name: "sid", Value: "valid-session", Path: "/"})
			_, _ = w.Write([]byte(loggedInIndex))
			return
		}
		_, _ = w.Write([]byte(`<html><body><div class="login-error">bad creds</div></body></html>`))
	})
	mux.HandleFunc("/index.php", func(w http.ResponseWriter, r *http.Request) {
		f.indexHits.Add(1)
		if authed(r) {
			_, _ = w.Write([]byte(loggedInIndex))
		} else {
			_, _ = w.Write([]byte(loggedOutIndex))
		}
	})
	mux.HandleFunc("/tracker.php", func(w http.ResponseWriter, r *http.Request) {
		if !authed(r) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		f.searchNM.Store(r.URL.Query().Get("nm"))
		_, _ = w.Write([]byte(searchResultsHTML))
	})
	_ = sessionCookie
	return mux
}

func newProvider(t *testing.T, srv *httptest.Server, config map[string]string) *Provider {
	t.Helper()
	raw := strings.ReplaceAll(testDef, "%BASE%", srv.URL)
	def, err := ParseDefinition([]byte(raw))
	if err != nil {
		t.Fatalf("ParseDefinition: %v", err)
	}
	p, err := New(def, config, WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return p
}

func TestSearchWithFormLogin(t *testing.T) {
	fx := &fixtureServer{}
	srv := httptest.NewServer(fx.handler())
	defer srv.Close()

	p := newProvider(t, srv, map[string]string{"username": "alice", "password": "s3cret"})

	results, err := p.Search(context.Background(), indexers.Query{Text: "Dune"})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}

	// Login flow: the engine fetched the login page once then POSTed creds.
	if fx.loginPageHits.Load() != 1 {
		t.Errorf("login page hits = %d, want 1", fx.loginPageHits.Load())
	}
	if fx.loginPosts.Load() != 1 {
		t.Errorf("login posts = %d, want 1", fx.loginPosts.Load())
	}
	if u, _ := fx.gotUser.Load().(string); u != "alice" {
		t.Errorf("posted username = %q, want alice", u)
	}
	if pw, _ := fx.gotPass.Load().(string); pw != "s3cret" {
		t.Errorf("posted password = %q, want s3cret", pw)
	}
	if nm, _ := fx.searchNM.Load().(string); nm != "Dune" {
		t.Errorf("search nm = %q, want Dune", nm)
	}

	if len(results) != 2 {
		t.Fatalf("results = %d, want 2", len(results))
	}
	r0 := results[0]
	if r0.Title != "Dune Part Two 2024 2160p" {
		t.Errorf("r0.Title = %q", r0.Title)
	}
	if r0.Indexer != "testtracker" {
		t.Errorf("r0.Indexer = %q", r0.Indexer)
	}
	if !strings.HasPrefix(r0.Magnet, "magnet:?xt=urn:btih:08ADA5A7") {
		t.Errorf("r0.Magnet = %q", r0.Magnet)
	}
	if r0.InfoHash != "08ada5a7a6183aae1e09d831df6748d566095a10" {
		t.Errorf("r0.InfoHash = %q (want lowercased, derived from magnet)", r0.InfoHash)
	}
	if r0.Seeders != 150 {
		t.Errorf("r0.Seeders = %d", r0.Seeders)
	}
	if r0.Leechers != 12 {
		t.Errorf("r0.Leechers = %d", r0.Leechers)
	}
	if r0.SizeBytes != 5*(1<<30) {
		t.Errorf("r0.SizeBytes = %d, want %d", r0.SizeBytes, 5*(1<<30))
	}
	if r0.PublishDate.IsZero() {
		t.Error("r0.PublishDate not parsed")
	}

	// A second search reuses the live session: login.test passes, so no new
	// login POST is issued.
	if _, err := p.Search(context.Background(), indexers.Query{Text: "Dune"}); err != nil {
		t.Fatalf("second Search: %v", err)
	}
	if fx.loginPosts.Load() != 1 {
		t.Errorf("login posts after 2nd search = %d, want still 1 (session reuse)", fx.loginPosts.Load())
	}
	// login.test (GET /index.php) is gated by loginVerifyTTL: within the TTL,
	// repeat searches must NOT re-probe the forum (the RuTracker throttle fix —
	// halves forum load per search). The initial login itself never GETs
	// /index.php (it POSTs /login.php), so the expected count across both
	// searches is 0.
	if fx.indexHits.Load() != 0 {
		t.Errorf("login.test hits = %d, want 0 (session liveness check should be TTL-cached, not per-search)", fx.indexHits.Load())
	}
}

func TestSearchLoginFailure(t *testing.T) {
	fx := &fixtureServer{}
	srv := httptest.NewServer(fx.handler())
	defer srv.Close()

	p := newProvider(t, srv, map[string]string{"username": "alice", "password": "wrong"})

	_, err := p.Search(context.Background(), indexers.Query{Text: "Dune"})
	if err == nil {
		t.Fatal("expected login failure error")
	}
	if !strings.Contains(err.Error(), "login") {
		t.Errorf("error = %v, want it to mention login", err)
	}
}

func TestCookieLogin(t *testing.T) {
	fx := &fixtureServer{}
	srv := httptest.NewServer(fx.handler())
	defer srv.Close()

	raw := strings.ReplaceAll(`
id: cookietracker
links:
  - %BASE%
login:
  method: cookie
  test:
    path: /index.php
    selector: a.logout
search:
  path: /tracker.php
  inputs:
    nm: "{{ .Keywords }}"
  rows: tr.result
  fields:
    title:
      selector: a.title
    download:
      selector: a.dl
      attribute: href
`, "%BASE%", srv.URL)
	def, err := ParseDefinition([]byte(raw))
	if err != nil {
		t.Fatalf("ParseDefinition: %v", err)
	}
	p, err := New(def, map[string]string{"cookie": "sid=valid-session"}, WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	results, err := p.Search(context.Background(), indexers.Query{Text: "Dune"})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if fx.loginPosts.Load() != 0 {
		t.Errorf("cookie login should not POST; got %d posts", fx.loginPosts.Load())
	}
	if len(results) != 2 {
		t.Fatalf("results = %d, want 2", len(results))
	}
}

func TestBuildSearchURL(t *testing.T) {
	def, err := ParseDefinition([]byte(`
id: x
links:
  - https://t.org
search:
  path: /tracker.php
  inputs:
    nm: "{{ .Keywords }}"
    o: "10"
  rows: tr
  fields:
    title:
      selector: a
    download:
      selector: a
      attribute: href
`))
	if err != nil {
		t.Fatal(err)
	}
	p, err := New(def, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := p.buildSearchURL(indexers.Query{Text: "hello world"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(got, "https://t.org/tracker.php?") {
		t.Errorf("url = %q", got)
	}
	if !strings.Contains(got, "nm=hello+world") {
		t.Errorf("url missing encoded keywords: %q", got)
	}
	if !strings.Contains(got, "o=10") {
		t.Errorf("url missing static input: %q", got)
	}
}

// Kinozal-класс трекеров: encoding windows-1251 → кириллица в query уходит как
// cp1251 percent-encoding (%E4%FE%ED%E0 для «дюна»), иначе поиск пуст.
func TestBuildSearchURLCp1251(t *testing.T) {
	def, err := ParseDefinition([]byte(`
id: kz
links:
  - https://t.org
search:
  path: /browse.php
  encoding: windows-1251
  inputs:
    s: "{{ .Keywords }}"
  rows: tr
  fields:
    title:
      selector: a
`))
	if err != nil {
		t.Fatal(err)
	}
	p, err := New(def, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := p.buildSearchURL(indexers.Query{Text: "дюна"})
	if err != nil {
		t.Fatal(err)
	}
	// cp1251 «дюна» = E4 FE ED E0; url.Values.Encode → %E4%FE%ED%E0 (регистр
	// hex может быть любым — сверяем без учёта регистра).
	if !strings.Contains(strings.ToUpper(got), "S=%E4%FE%ED%E0") {
		t.Errorf("ожидали cp1251-кодировку s=%%E4%%FE%%ED%%E0, получили %q", got)
	}
}

// Пагинация (search.pages): движок листает N страниц, склеивает строки с
// дедупом по id и останавливается на пустой странице. Kinozal сортирует по
// дате и режет 50 строками — без пагинации старые сезоны богатых шоу
// терялись («Извне» S1 без кинозала, репорт 2026-07-02).
func TestSearchPagination(t *testing.T) {
	mux := http.NewServeMux()
	row := func(id, name, seed string) string {
		return `<tr class="res"><td class="t"><a href="/d.php?id=` + id + `">` + name + `</a>` +
			`<a class="m" href="magnet:?xt=urn:btih:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa` + id + `">m</a></td><td class="s">` + seed + `</td></tr>`
	}
	page0 := `<html><body><table>` + row("1", "Show S4 2026", "50") + row("2", "Show S3 2024", "40") + `</table></body></html>`
	page1 := `<html><body><table>` + row("2", "Show S3 2024", "40") + row("3", "Show S1 2022", "30") + `</table></body></html>`
	var hits []string
	mux.HandleFunc("/browse.php", func(w http.ResponseWriter, r *http.Request) {
		hits = append(hits, r.URL.Query().Get("page"))
		switch r.URL.Query().Get("page") {
		case "", "0":
			_, _ = w.Write([]byte(page0))
		case "1":
			_, _ = w.Write([]byte(page1))
		default:
			_, _ = w.Write([]byte(`<html><body><table></table></body></html>`))
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	raw := `
id: paged
name: Paged
links:
  - ` + srv.URL + `
search:
  path: browse.php
  inputs:
    s: "{{ .Keywords }}"
  rows: tr.res
  pages: 3
  page_input: page
  page_start: 0
  fields:
    title:
      selector: td.t a
    id:
      selector: td.t a
      attribute: href
      filters:
        - name: regexp
          args: ['id=(\d+)']
    seeders:
      selector: td.s
    magnet:
      selector: a.m
      attribute: href
`
	def, err := ParseDefinition([]byte(raw))
	if err != nil {
		t.Fatalf("ParseDefinition: %v", err)
	}
	p, err := New(def, map[string]string{}, WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	results, err := p.Search(context.Background(), indexers.Query{Text: "Show"})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	// 3 строки после дедупа (id=2 повторяется на границе страниц).
	if len(results) != 3 {
		t.Fatalf("want 3 deduped results, got %d: %+v", len(results), results)
	}
	// Третья страница пуста → стоп (3 запроса: '', '1', '2').
	if len(hits) != 3 {
		t.Errorf("want 3 page fetches, got %d (%v)", len(hits), hits)
	}
	found := map[string]bool{}
	for _, r := range results {
		found[r.ID] = true
	}
	if !found["1"] || !found["2"] || !found["3"] {
		t.Errorf("ids 1,2,3 expected, got %v", found)
	}
}
