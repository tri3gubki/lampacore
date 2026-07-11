// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package indexers

import (
	"regexp"
	"strings"
)

// btihRe matches the v1 (btih) info hash embedded in a magnet URI's `xt`
// parameter. Compiled once at package load; reused by every provider.
var btihRe = regexp.MustCompile(`(?i)xt=urn:btih:([0-9a-z]+)`)

// InfoHashFromMagnet extracts the lower-cased btih info hash from a magnet URI,
// returning "" when the URI carries no btih hash (e.g. a plain .torrent URL).
//
// Providers that already learn the info hash from structured metadata should
// prefer that; this is the fallback that lets magnet-only releases dedupe by
// hash across sources.
func InfoHashFromMagnet(magnet string) string {
	m := btihRe.FindStringSubmatch(magnet)
	if len(m) < 2 {
		return ""
	}
	return strings.ToLower(m[1])
}

var (
	// yearTokenRe matches a bare release year token (1900–2099).
	yearTokenRe = regexp.MustCompile(`^(19|20)\d{2}$`)
	// matchSplitRe splits on any run of non-(letter|digit), Unicode-aware so it
	// works for both Latin and Cyrillic titles.
	matchSplitRe = regexp.MustCompile(`[^\p{L}\p{N}]+`)
	// yearMarkRe / qualMarkRe locate a year or quality/source/codec marker inside
	// a title segment — the boundary where the show name ends and metadata begins.
	yearMarkRe = regexp.MustCompile(`(19|20)\d{2}`)
	qualMarkRe = regexp.MustCompile(`(?i)(2160p?|1080[pi]?|720[pi]?|480[pi]?|4k|uhd|web-?dl|web-?rip|bd-?rip|hd-?rip|dvd-?rip|dvd-?remux|hdtv|sat-?rip|tv-?rip|remux|blu-?ray|bdremux|hdrezka|hevc|x-?26[45]|h\.?26[45])`)
	// seasonParenRe: a parenthetical carrying season/episode OR edition metadata
	// (IMAX, Director's Cut, Extended, …) — stripped from a name segment so
	// "Друзья (2 сезон: …)" → "Друзья" and "Oppenheimer (IMAX)" → "Oppenheimer".
	seasonParenRe = regexp.MustCompile(`(?i)\([^()]*(сезон|season|сери[ийяю]|episode|эпизод|выпуск|imax|director|extended|theatrical|unrated|remaster|ultimate|special edition|режисс|расширен|театральн)[^()]*\)`)
)

// earliestBoundary returns the byte index of the first year or quality marker in
// s, or -1 if none. Markers are ASCII, so the index is always a valid rune
// boundary safe to slice on.
func earliestBoundary(s string) int {
	idx := -1
	if loc := yearMarkRe.FindStringIndex(s); loc != nil {
		idx = loc[0]
	}
	if loc := qualMarkRe.FindStringIndex(s); loc != nil && (idx == -1 || loc[0] < idx) {
		idx = loc[0]
	}
	return idx
}

// matchTokens lower-cases, folds ё→е, splits on non-alphanumeric runs and keeps
// word tokens of length >= 2, excluding bare year tokens (the year is matched
// separately by callers). Cyrillic-aware.
func matchTokens(s string) []string {
	s = strings.ReplaceAll(strings.ToLower(s), "ё", "е")
	parts := matchSplitRe.Split(s, -1)
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if len([]rune(p)) < 2 || yearTokenRe.MatchString(p) {
			continue
		}
		out = append(out, p)
	}
	return out
}

// nameSegments extracts the show-name candidates from a release title. Russian
// trackers format titles as "Name / OrigName / Year / voices / quality" with
// " / " separators: we take leading segments up to the first year/quality field
// and strip season/episode parentheticals. Returns ≥1 candidate (Cyrillic and/or
// original-language), each compared symmetrically by the caller.
func nameSegments(title string) []string {
	segs := strings.Split(title, "/")
	names := make([]string, 0, len(segs))
	for _, raw := range segs {
		s := strings.TrimSpace(seasonParenRe.ReplaceAllString(raw, " "))
		if s == "" {
			continue
		}
		cut := earliestBoundary(s)
		if cut == 0 {
			break // segment starts with metadata (year/quality) — names end
		}
		if cut > 0 {
			if name := strings.TrimSpace(s[:cut]); name != "" {
				names = append(names, name) // name then metadata glued in one segment
			}
			break
		}
		names = append(names, s) // whole segment is a name
	}
	if len(names) == 0 {
		first := title
		if len(segs) > 0 {
			first = segs[0]
		}
		names = append(names, first)
	}
	return names
}

// uniqTokenSet returns the distinct match-tokens of s as a set.
func uniqTokenSet(s string) map[string]struct{} {
	set := make(map[string]struct{})
	for _, t := range matchTokens(s) {
		set[t] = struct{}{}
	}
	return set
}

// pairRel scores one query-title token set (a) against one release name-segment
// set (b). Base is the Sørensen–Dice coefficient 2·|A∩B|/(|A|+|B|): symmetric, so
// "Друзья" and "Друзья и соседи" no longer score equal.
// Plus a CONTAINMENT bonus: if the query (>=2 tokens) is FULLY inside the name
// (recall=1), it's the same show under a fuller/subtitle name ("Время приключений
// с Финном и Джейком", "Adventure Time with Finn & Jake") — Dice would penalise
// the extra words, so lift to 0.9 (year/season give precision). Single-token
// queries stay strict (Dice) to avoid generic same-word collisions.
func pairRel(a, b map[string]struct{}) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	small, large := a, b
	if len(b) < len(a) {
		small, large = b, a
	}
	inter := 0
	for k := range small {
		if _, ok := large[k]; ok {
			inter++
		}
	}
	d := float64(2*inter) / float64(len(a)+len(b))
	if len(a) >= 2 && inter == len(a) && d < 0.9 {
		return 0.9
	}
	return d
}

// Relevance scores how well a result title matches a free-text query: the best
// Sørensen–Dice overlap between the query tokens and any name segment of the
// title (segments split on " / ", metadata stripped). Range [0,1]; returns 1.0
// when the query has no usable tokens (neutral — don't penalise).
//
// Russian trackers title releases bilingually ("Друзья / Friends / 1994 / …"):
// splitting on " / " lets the Russian OR original name match the right release
// (≈1.0), while a same-word superset ("Друзья и соседи", "Молодой Шерлок") only
// reaches ~0.5 and is out-ranked. Token recall could not tell them apart (any
// title containing the query word scored 1.0), which let high-seeder collisions
// eat the hash-resolve budget and starve the real release's seasons. Used to
// order hash resolution and to rank merged results.
func Relevance(title, query string) float64 {
	qset := uniqTokenSet(query)
	if len(qset) == 0 {
		return 1.0
	}
	best := 0.0
	for _, name := range nameSegments(title) {
		if d := pairRel(qset, uniqTokenSet(name)); d > best {
			best = d
		}
	}
	return best
}

// SplitCategories splits a comma-separated category string into trimmed,
// non-empty parts, returning nil for an empty input.
func SplitCategories(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
