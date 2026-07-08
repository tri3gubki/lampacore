// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package cardigann

import (
	"fmt"
	"strings"
	"testing"

	"golang.org/x/net/html"
)

const domHTML = `<html><body>
<table id="results">
  <tr class="tCenter hl-tr">
    <td class="t-title"><a class="tLink" href="viewtopic.php?t=1">First Release 1080p</a></td>
    <td class="tor-size" data-ts="1610000000">1.46 GB</td>
    <td class="seedmed"><b class="seedmed">123</b></td>
    <td class="leechmed">7</td>
    <td><a class="magnet-link" href="magnet:?xt=urn:btih:AAAA">M</a></td>
  </tr>
  <tr class="tCenter hl-tr">
    <td class="t-title"><a class="tLink" href="viewtopic.php?t=2">Second Release 720p</a></td>
    <td class="tor-size">700 MB</td>
    <td class="seedmed"><b class="seedmed">45</b></td>
    <td class="leechmed">2</td>
    <td><a class="magnet-link" href="magnet:?xt=urn:btih:BBBB">M</a></td>
  </tr>
  <tr class="other">
    <td>ignore me</td>
  </tr>
</table>
</body></html>`

func parseDoc(t *testing.T, s string) *Selection {
	t.Helper()
	root, err := html.Parse(strings.NewReader(s))
	if err != nil {
		t.Fatal(err)
	}
	return newDocument(root)
}

func TestFindRowsAndFields(t *testing.T) {
	doc := parseDoc(t, domHTML)

	rows := doc.Find("tr.tCenter.hl-tr")
	if rows.Length() != 2 {
		t.Fatalf("rows = %d, want 2 (tr.other must not match)", rows.Length())
	}

	var titles, hashes []string
	rows.Each(func(_ int, row *Selection) {
		titles = append(titles, row.Find("a.tLink").First().Text())
		href := row.Find("a.magnet-link").First().AttrOr("href", "")
		hashes = append(hashes, href)
	})
	if len(titles) != 2 || titles[0] != "First Release 1080p" || titles[1] != "Second Release 720p" {
		t.Errorf("titles = %v", titles)
	}
	if hashes[0] != "magnet:?xt=urn:btih:AAAA" || hashes[1] != "magnet:?xt=urn:btih:BBBB" {
		t.Errorf("hashes = %v", hashes)
	}
}

func TestSelectorVariants(t *testing.T) {
	doc := parseDoc(t, domHTML)

	if got := doc.Find("#results").Length(); got != 1 {
		t.Errorf("#results = %d, want 1", got)
	}
	if got := doc.Find("td.tor-size").Length(); got != 2 {
		t.Errorf("td.tor-size = %d, want 2", got)
	}
	// Attribute presence selector.
	if got := doc.Find("td[data-ts]").Length(); got != 1 {
		t.Errorf("td[data-ts] = %d, want 1", got)
	}
	// Attribute value selector.
	if got := doc.Find(`a[href="viewtopic.php?t=1"]`).Length(); got != 1 {
		t.Errorf("a[href=...] = %d, want 1", got)
	}
	// Descendant combinator.
	if got := doc.Find("table tr.tCenter b.seedmed").Length(); got != 2 {
		t.Errorf("descendant = %d, want 2", got)
	}
	// nth-child: second row's third td is the seedmed cell.
	first := doc.Find("tr.tCenter.hl-tr").First()
	if got := first.Find("td:nth-child(3)").First().Text(); got != "123" {
		t.Errorf("nth-child(3) text = %q, want 123", got)
	}
}

func TestCompileSelectorRejectsUnsupported(t *testing.T) {
	bad := []string{
		"",
		"a > b",     // child combinator unsupported (parsed as two descendants of "a", ">", "b") -> '>' is invalid token
		"a:hover",   // unsupported pseudo
		"td[unterm", // unterminated attr
		"a:nth-child(x)",
	}
	for _, s := range bad {
		if _, err := compileSelector(s); err == nil {
			t.Errorf("compileSelector(%q) succeeded, want error", s)
		}
	}
}

// ---------------------------------------------------------------------------
// Extended coverage suite (added 2026-05).
//
// dom.go implements a deliberate subset of CSS used by Cardigann tracker
// definitions. Tests below cover both the supported subset thoroughly AND
// the unsupported syntax that MUST be rejected at parse time so a broken
// definition fails loudly. See top-of-file comment in dom.go.
// ---------------------------------------------------------------------------

func mustParse(t *testing.T, s string) *Selection {
	t.Helper()
	return parseDoc(t, s)
}

// --- core Selection methods on edge cases ----------------------------------

func TestEmptySelectionMethods(t *testing.T) {
	doc := mustParse(t, domHTML)
	empty := doc.Find("nope-tag")
	if empty.Length() != 0 {
		t.Fatalf("expected empty selection, got len=%d", empty.Length())
	}
	// Methods on an empty selection must return zero values, not panic.
	if got := empty.First().Length(); got != 0 {
		t.Errorf("First on empty len=%d, want 0", got)
	}
	if got := empty.Text(); got != "" {
		t.Errorf("Text on empty = %q, want \"\"", got)
	}
	if v, ok := empty.Attr("href"); ok || v != "" {
		t.Errorf("Attr on empty = (%q,%v), want (\"\",false)", v, ok)
	}
	if got := empty.AttrOr("href", "fallback"); got != "fallback" {
		t.Errorf("AttrOr default = %q, want fallback", got)
	}
	// Each on empty should be a no-op.
	called := 0
	empty.Each(func(_ int, _ *Selection) { called++ })
	if called != 0 {
		t.Errorf("Each on empty called %d times, want 0", called)
	}
}

func TestAttrPresentVsAbsent(t *testing.T) {
	doc := mustParse(t, `<html><body><a href="x" data-flag="">hi</a></body></html>`)
	a := doc.Find("a").First()
	if v, ok := a.Attr("href"); !ok || v != "x" {
		t.Errorf("Attr(href) = (%q,%v), want (x,true)", v, ok)
	}
	// Empty-string attribute is still present.
	if v, ok := a.Attr("data-flag"); !ok || v != "" {
		t.Errorf("Attr(data-flag) = (%q,%v), want (\"\",true)", v, ok)
	}
	if _, ok := a.Attr("missing"); ok {
		t.Errorf("Attr(missing) should report not present")
	}
	if got := a.AttrOr("missing", "DEF"); got != "DEF" {
		t.Errorf("AttrOr(missing,DEF) = %q", got)
	}
}

// --- pseudo-class :first-child --------------------------------------------

func TestFirstChildPseudo(t *testing.T) {
	htmlSrc := `<html><body>
		<ul>
			<li>one</li>
			<li>two</li>
			<li>three</li>
		</ul>
		<ul>
			<li>alpha</li>
			<li>beta</li>
		</ul>
	</body></html>`
	doc := mustParse(t, htmlSrc)

	firsts := doc.Find("li:first-child")
	if firsts.Length() != 2 {
		t.Fatalf("li:first-child len=%d, want 2", firsts.Length())
	}
	var texts []string
	firsts.Each(func(_ int, s *Selection) { texts = append(texts, s.Text()) })
	if texts[0] != "one" || texts[1] != "alpha" {
		t.Errorf("first-child texts = %v, want [one alpha]", texts)
	}

	// Combined with tag and class.
	doc2 := mustParse(t, `<html><body><div><a class="x">a</a><a class="x">b</a></div></body></html>`)
	if got := doc2.Find("a.x:first-child").Length(); got != 1 {
		t.Errorf("a.x:first-child = %d, want 1", got)
	}
}

// --- pseudo-class :nth-child ----------------------------------------------

func TestNthChildVarious(t *testing.T) {
	doc := mustParse(t, `<html><body><table><tr>
		<td>c1</td><td>c2</td><td>c3</td><td>c4</td>
	</tr></table></body></html>`)

	for _, tc := range []struct {
		n    int
		want string
	}{{1, "c1"}, {2, "c2"}, {3, "c3"}, {4, "c4"}} {
		got := doc.Find(fmt.Sprintf("td:nth-child(%d)", tc.n)).First().Text()
		if got != tc.want {
			t.Errorf("nth-child(%d) = %q, want %q", tc.n, got, tc.want)
		}
	}

	// nth-child past end → no match.
	if got := doc.Find("td:nth-child(99)").Length(); got != 0 {
		t.Errorf("nth-child(99) = %d, want 0", got)
	}
}

// --- attribute selectors (supported subset) -------------------------------

func TestAttrPresenceAndEquality(t *testing.T) {
	src := `<html><body>
		<a href="/a">A</a>
		<a href="/b" rel="nofollow">B</a>
		<a>C</a>
	</body></html>`
	doc := mustParse(t, src)

	if got := doc.Find("a[href]").Length(); got != 2 {
		t.Errorf("a[href] = %d, want 2", got)
	}
	if got := doc.Find("a[rel]").Length(); got != 1 {
		t.Errorf("a[rel] = %d, want 1", got)
	}
	if got := doc.Find(`a[href="/a"]`).Length(); got != 1 {
		t.Errorf("a[href=/a] = %d, want 1", got)
	}
	// Single-quoted attribute values are accepted (compileAttr trims both " and ').
	if got := doc.Find(`a[href='/b']`).Length(); got != 1 {
		t.Errorf("a[href='/b'] = %d, want 1", got)
	}
	// Unquoted value also fine.
	if got := doc.Find(`a[href=/a]`).Length(); got != 1 {
		t.Errorf("a[href=/a unquoted] = %d, want 1", got)
	}
	// Equality is exact, not substring (substring matchers are unsupported).
	if got := doc.Find(`a[href="/"]`).Length(); got != 0 {
		t.Errorf("a[href=/] = %d, want 0 (exact match only)", got)
	}
}

// --- descendant combinator + multi-step ancestry --------------------------

func TestDescendantChain(t *testing.T) {
	src := `<html><body>
		<div class="outer">
			<section><p><a class="hit">in section</a></p></section>
		</div>
		<div class="other">
			<a class="hit">not in section</a>
		</div>
	</body></html>`
	doc := mustParse(t, src)

	if got := doc.Find("div.outer a.hit").Length(); got != 1 {
		t.Errorf("div.outer a.hit = %d, want 1", got)
	}
	if got := doc.Find("div.outer section p a").Length(); got != 1 {
		t.Errorf("4-step chain = %d, want 1", got)
	}
	// Order matters: section is inside outer, not the other way around.
	if got := doc.Find("section div.outer a").Length(); got != 0 {
		t.Errorf("reversed chain = %d, want 0", got)
	}
}

// --- compound on the same element -----------------------------------------

func TestCompoundConstraints(t *testing.T) {
	src := `<html><body>
		<a id="primary" class="btn lg" href="/x" data-action="go">X</a>
		<a class="btn" href="/y">Y</a>
		<a id="other" class="btn lg">Z</a>
	</body></html>`
	doc := mustParse(t, src)

	if got := doc.Find("a.btn.lg").Length(); got != 2 {
		t.Errorf("a.btn.lg = %d, want 2", got)
	}
	if got := doc.Find("a#primary.btn.lg[href][data-action]").Length(); got != 1 {
		t.Errorf("compound everything = %d, want 1", got)
	}
	// Compound where one piece doesn't match -> 0.
	if got := doc.Find("a#primary.btn.missing").Length(); got != 0 {
		t.Errorf("missing class compound = %d, want 0", got)
	}
}

// --- deeply nested DOM ----------------------------------------------------

func TestDeeplyNested(t *testing.T) {
	depth := 25
	var sb strings.Builder
	sb.WriteString("<html><body>")
	for i := 0; i < depth; i++ {
		sb.WriteString(`<div class="level">`)
	}
	sb.WriteString(`<span class="needle">found</span>`)
	for i := 0; i < depth; i++ {
		sb.WriteString(`</div>`)
	}
	sb.WriteString("</body></html>")
	doc := mustParse(t, sb.String())

	if got := doc.Find("span.needle").First().Text(); got != "found" {
		t.Errorf("needle text = %q, want found", got)
	}
	if got := doc.Find("div.level span.needle").Length(); got != 1 {
		t.Errorf("descendant on deep DOM = %d, want 1", got)
	}
	if got := doc.Find("body div.level").Length(); got != depth {
		t.Errorf("counting all .level = %d, want %d", got, depth)
	}
}

// --- malformed / unusual HTML ---------------------------------------------

func TestMalformedHTML(t *testing.T) {
	// x/net/html is very forgiving: unclosed tags get auto-closed, the parser
	// inserts implicit html/head/body wrappers, etc. We just want to make
	// sure dom.go does not panic and still finds elements.
	cases := []string{
		`<div><p>unclosed`,
		`<a href=x>no quotes`,
		`<table><tr><td>only-td`,
		``, // empty body
		`plain text no tags`,
	}
	for _, src := range cases {
		doc := mustParse(t, src)
		// Should not panic regardless of contents.
		_ = doc.Find("a").Length()
		_ = doc.Find("p").Length()
	}
}

func TestEmptyDocument(t *testing.T) {
	doc := mustParse(t, "")
	if got := doc.Find("a").Length(); got != 0 {
		t.Errorf("empty doc Find(a) = %d, want 0", got)
	}
	// Even pseudo-class shouldn't trip on empty doc.
	if got := doc.Find("li:first-child").Length(); got != 0 {
		t.Errorf("empty doc Find(li:first-child) = %d, want 0", got)
	}
}

// --- Find on a sub-Selection vs document -----------------------------------

func TestFindScopedToSubSelection(t *testing.T) {
	src := `<html><body>
		<div id="a"><span>A</span></div>
		<div id="b"><span>B</span></div>
	</body></html>`
	doc := mustParse(t, src)
	// document-level: both spans.
	if got := doc.Find("span").Length(); got != 2 {
		t.Errorf("doc span = %d, want 2", got)
	}
	// Scoped to #a: only one.
	a := doc.Find("#a").First()
	if got := a.Find("span").Length(); got != 1 {
		t.Errorf("#a span = %d, want 1", got)
	}
	if got := a.Find("span").First().Text(); got != "A" {
		t.Errorf("#a span text = %q, want A", got)
	}
}

// --- dedup: a node matched by multiple roots in a sub-Selection -----------

func TestFindDeduplicatesAcrossRoots(t *testing.T) {
	src := `<html><body>
		<section class="s"><article class="art"><p class="hit">x</p></article></section>
	</body></html>`
	doc := mustParse(t, src)
	// Make a Selection of two roots, one of which contains the other.
	// Both will descend into the same <p.hit>, but Find must return it once.
	multi := &Selection{nodes: append([]*html.Node(nil),
		doc.Find("section.s").nodes...,
	)}
	multi.nodes = append(multi.nodes, doc.Find("article.art").nodes...)
	if got := multi.Find("p.hit").Length(); got != 1 {
		t.Errorf("dedup test len=%d, want 1", got)
	}
}

// --- malformed selectors: must surface as compile errors ------------------

func TestCompileSelectorErrorCases(t *testing.T) {
	cases := map[string]string{
		"empty string":            "",
		"only whitespace":         "   \t  ",
		"empty class":             "a.",
		"empty id":                "a#",
		"unterminated attr":       "a[href",
		"empty attr brackets":     "a[]",
		"unterminated pseudo arg": "a:nth-child(3",
		"nth-child non-numeric":   "a:nth-child(odd)",
		"nth-child zero":          "a:nth-child(0)",
		"nth-child negative":      "a:nth-child(-1)",
		"unknown pseudo":          "a:last-child",
		"stray bracket":           "a]",
		"child combinator":        "a > b",
		"adjacent sibling":        "a + b",
		"general sibling":         "a ~ b",
		"comma multi-selector":    "a, b",
	}
	for name, sel := range cases {
		if _, err := compileSelector(sel); err == nil {
			t.Errorf("%s: compileSelector(%q) should have errored", name, sel)
		}
	}
}

// Find with an invalid selector must return an empty Selection (not panic).
func TestFindWithInvalidSelectorIsEmpty(t *testing.T) {
	doc := mustParse(t, domHTML)
	got := doc.Find("a > b") // unsupported -> compile error -> empty
	if got.Length() != 0 {
		t.Errorf("invalid selector returned len=%d, want 0", got.Length())
	}
}

// --- real-world Kinozal fixtures ------------------------------------------

// Mirrors a slice of an actual Kinozal search-results page. Selectors used:
//
//	rows:                     tr.bg
//	td.nam a                  → title + details link
//	td:nth-child(4)           → size column
//	td.sl_s                   → seeders
//	td.sl_p                   → leechers
//	td:nth-child(7)           → date
const kinozalHTML = `<html><body>
<table class="t_peer">
  <tr class="bg">
    <td class="nam"><a href="/details.php?id=111">Movie One 2024 1080p</a></td>
    <td class="s">cat</td>
    <td class="s">ru</td>
    <td>4.20 GB</td>
    <td class="sl_s">12</td>
    <td class="sl_p">3</td>
    <td>2024-01-15</td>
  </tr>
  <tr class="bg">
    <td class="nam"><a href="/details.php?id=222">Movie Two 2023 720p</a></td>
    <td class="s">cat</td>
    <td class="s">ru</td>
    <td>1.50 GB</td>
    <td class="sl_s">7</td>
    <td class="sl_p">1</td>
    <td>2023-12-01</td>
  </tr>
  <tr class="header"><td>noise</td></tr>
</table>
</body></html>`

func TestKinozalSelectors(t *testing.T) {
	doc := mustParse(t, kinozalHTML)

	rows := doc.Find("tr.bg")
	if rows.Length() != 2 {
		t.Fatalf("rows = %d, want 2", rows.Length())
	}

	type row struct {
		title, link, size, seeds, leech, date string
	}
	var got []row
	rows.Each(func(_ int, r *Selection) {
		a := r.Find("td.nam a").First()
		got = append(got, row{
			title: a.Text(),
			link:  a.AttrOr("href", ""),
			size:  strings.TrimSpace(r.Find("td:nth-child(4)").First().Text()),
			seeds: r.Find("td.sl_s").First().Text(),
			leech: r.Find("td.sl_p").First().Text(),
			date:  r.Find("td:nth-child(7)").First().Text(),
		})
	})

	want := []row{
		{"Movie One 2024 1080p", "/details.php?id=111", "4.20 GB", "12", "3", "2024-01-15"},
		{"Movie Two 2023 720p", "/details.php?id=222", "1.50 GB", "7", "1", "2023-12-01"},
	}
	if len(got) != len(want) {
		t.Fatalf("rows mismatch: %d vs %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("row %d: got %+v, want %+v", i, got[i], want[i])
		}
	}
}

// Mirrors the Kinozal details page selector used to find the magnet link:
//
//	selector: a.u1
func TestKinozalDetailsMagnetSelector(t *testing.T) {
	src := `<html><body>
		<div class="mn1_content">
			<a class="u1" href="magnet:?xt=urn:btih:DEADBEEF&dn=Movie">Magnet</a>
		</div>
	</body></html>`
	doc := mustParse(t, src)
	got := doc.Find("a.u1").First().AttrOr("href", "")
	if got != "magnet:?xt=urn:btih:DEADBEEF&dn=Movie" {
		t.Errorf("magnet href = %q", got)
	}
}

// --- attribute matching with special characters in values ------------------

func TestAttrValuesWithSpecialChars(t *testing.T) {
	src := `<html><body>
		<a href="/details.php?id=42&amp;t=1">link</a>
	</body></html>`
	doc := mustParse(t, src)
	// HTML entity in attribute value is decoded by parser; selector matches the decoded form.
	if got := doc.Find(`a[href="/details.php?id=42&t=1"]`).Length(); got != 1 {
		t.Errorf("entity-decoded attr match = %d, want 1", got)
	}
}

// --- element index sanity on parents with non-element children -----------

func TestNthChildIgnoresTextNodes(t *testing.T) {
	// Text-node siblings between elements must not shift element indexing.
	src := `<html><body><ul>
		text-before
		<li>one</li>
		<!-- comment --><li>two</li>
		<li>three</li>
	</ul></body></html>`
	doc := mustParse(t, src)
	if got := doc.Find("li:nth-child(1)").First().Text(); got != "one" {
		t.Errorf("nth-child(1) = %q, want one", got)
	}
	if got := doc.Find("li:nth-child(2)").First().Text(); got != "two" {
		t.Errorf("nth-child(2) = %q, want two", got)
	}
	if got := doc.Find("li:nth-child(3)").First().Text(); got != "three" {
		t.Errorf("nth-child(3) = %q, want three", got)
	}
}
