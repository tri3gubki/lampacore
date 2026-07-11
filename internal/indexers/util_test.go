// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package indexers

import (
	"reflect"
	"testing"
)

func TestInfoHashFromMagnet(t *testing.T) {
	cases := map[string]string{
		"magnet:?xt=urn:btih:08ADA5A7A6183AAE1E09D831DF6748D566095A10&dn=x": "08ada5a7a6183aae1e09d831df6748d566095a10",
		"magnet:?dn=x&xt=urn:btih:abcdef0123456789":                         "abcdef0123456789",
		"http://tracker.example/download/abc.torrent":                       "",
		"":                             "",
		"magnet:?xt=urn:ed2k:deadbeef": "", // not a btih hash
	}
	for in, want := range cases {
		if got := InfoHashFromMagnet(in); got != want {
			t.Errorf("InfoHashFromMagnet(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRelevance(t *testing.T) {
	cases := []struct {
		title string
		query string
		want  float64
	}{
		// Bilingual Russian-tracker title, Latin query — all tokens present.
		{"Дюна: Часть вторая / Dune: Part Two (2024) 2160p", "Dune Part Two 2024", 1},
		// Russian query against the same bilingual title.
		{"Дюна: Часть вторая / Dune: Part Two (2024) 2160p", "Дюна Часть вторая", 1},
		// Wrong release, same year — no token overlap.
		{"Иллюзия обмана / Now You See Me (2024) 2160p", "Dune Part Two 2024", 0},
		// Partial overlap, symmetric Dice: name "The Matrix Reloaded" (3 tokens)
		// vs query "Matrix Revolutions" (2) → 2·1/(3+2) = 0.4.
		{"The Matrix Reloaded 1080p", "Matrix Revolutions", 0.4},
		// Year-only / sub-2-char query tokens are ignored → neutral 1.0.
		{"Anything at all", "2024", 1},
		// ё folding: query "ёлки" matches title "елки".
		{"Елки 2010 1080p", "Ёлки", 1},
		// Exact bilingual match — Russian query hits the Russian name segment.
		{"Друзья (5 сезон: 1-24 серии из 24) / Friends / 1998-1999 / ПМ", "Друзья", 1},
		// Same-word SUPERSET (different show) must score BELOW the exact match so
		// it can't out-rank the real release in the hash-resolve budget.
		{"Друзья и соседи (2 сезон) / Your Friends & Neighbors / 2025", "Друзья", 2.0 / 3.0},
		{"Молодой Шерлок (1 сезон) / Young Sherlock / 2026 / ДБ", "Шерлок", 2.0 / 3.0},
		// CONTAINMENT: query (>=2 tokens) fully inside a fuller/subtitle name →
		// lifted to 0.9 (Kinozal titles the show longer than TMDB). Year disambiguates.
		{"Время приключений с Финном и Джейком (1 сезон) / Adventure Time with Finn & Jake / 2010", "Время приключений", 0.9},
		{"Время приключений с Финном и Джейком (1 сезон) / Adventure Time with Finn & Jake / 2010", "Adventure Time", 0.9},
		// ...but a single-token query stays strict (no containment bonus).
		{"Друзья и соседи (2 сезон) / Your Friends & Neighbors / 2025", "Соседи", 2.0 / 3.0},
	}
	for _, tc := range cases {
		if got := Relevance(tc.title, tc.query); got != tc.want {
			t.Errorf("Relevance(%q, %q) = %v, want %v", tc.title, tc.query, got, tc.want)
		}
	}
}

func TestSplitCategories(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"", nil},
		{"2000", []string{"2000"}},
		{"2000,2160", []string{"2000", "2160"}},
		{" 2000 , , 2160 ", []string{"2000", "2160"}},
		// An all-separators input yields an empty (non-nil) slice, which dedupe
		// and the API marshaller both treat the same as no categories.
		{",,", []string{}},
	}
	for _, tc := range cases {
		if got := SplitCategories(tc.in); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("SplitCategories(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}
