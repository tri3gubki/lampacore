// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package cardigann

import "testing"

func TestFilterRegexp(t *testing.T) {
	// First capture group wins.
	got, err := applyFilter("Size: 1.46 GB ", Filter{Name: filterRegexp, Args: []string{`([0-9.]+\s*[A-Za-z]+)`}})
	if err != nil {
		t.Fatal(err)
	}
	if got != "1.46 GB" {
		t.Errorf("regexp group = %q, want %q", got, "1.46 GB")
	}

	// No group: whole match.
	got, _ = applyFilter("abc123def", Filter{Name: filterRegexp, Args: []string{`[0-9]+`}})
	if got != "123" {
		t.Errorf("regexp whole-match = %q, want 123", got)
	}

	// No match: empty.
	got, _ = applyFilter("nope", Filter{Name: filterRegexp, Args: []string{`[0-9]+`}})
	if got != "" {
		t.Errorf("regexp no-match = %q, want empty", got)
	}

	if _, err := applyFilter("x", Filter{Name: filterRegexp}); err == nil {
		t.Error("expected error with no pattern arg")
	}
}

func TestFilterReplace(t *testing.T) {
	got, err := applyFilter("a.b.c", Filter{Name: filterReplace, Args: []string{".", "-"}})
	if err != nil {
		t.Fatal(err)
	}
	if got != "a-b-c" {
		t.Errorf("replace = %q, want a-b-c", got)
	}

	// Multiple pairs.
	got, _ = applyFilter("foo bar", Filter{Name: filterReplace, Args: []string{"foo", "baz", "bar", "qux"}})
	if got != "baz qux" {
		t.Errorf("replace pairs = %q, want 'baz qux'", got)
	}

	if _, err := applyFilter("x", Filter{Name: filterReplace, Args: []string{"only"}}); err == nil {
		t.Error("expected error with odd arg count")
	}
}

func TestFilterTrim(t *testing.T) {
	if got := filterTrimFn("  hi  ", nil); got != "hi" {
		t.Errorf("trim default = %q", got)
	}
	if got := filterTrimFn("xxhixx", []string{"x"}); got != "hi" {
		t.Errorf("trim cutset = %q", got)
	}
}

func TestFilterPrependAppend(t *testing.T) {
	got, _ := applyFilter("id", Filter{Name: filterPrepend, Args: []string{"magnet:?xt="}})
	if got != "magnet:?xt=id" {
		t.Errorf("prepend = %q", got)
	}
	got, _ = applyFilter("base", Filter{Name: filterAppend, Args: []string{".torrent"}})
	if got != "base.torrent" {
		t.Errorf("append = %q", got)
	}
}

func TestFilterDateparse(t *testing.T) {
	cases := []struct{ in, wantPrefix string }{
		{"2026-05-15 12:30:00", "2026-05-15T12:30:00"},
		{"15.05.2026 12:30", "2026-05-15T12:30:00"},
		{"15 May 2026", "2026-05-15T00:00:00"},
	}
	for _, tc := range cases {
		got, err := applyFilter(tc.in, Filter{Name: filterDateparse})
		if err != nil {
			t.Fatalf("dateparse(%q): %v", tc.in, err)
		}
		if got == "" || got[:len(tc.wantPrefix)] != tc.wantPrefix {
			t.Errorf("dateparse(%q) = %q, want prefix %q", tc.in, got, tc.wantPrefix)
		}
	}
	// Unparseable yields empty, not an error.
	got, err := applyFilter("not a date", Filter{Name: filterDateparse})
	if err != nil || got != "" {
		t.Errorf("dateparse(garbage) = (%q,%v), want empty/no-error", got, err)
	}
}

func TestFilterQuerystring(t *testing.T) {
	cases := []struct{ in, param, want string }{
		{"https://t.org/dl.php?t=12345&x=1", "t", "12345"},
		{"dl.php?id=abc", "id", "abc"},
		{"?a=1&b=2", "b", "2"},
		{"https://t.org/dl.php?t=12345", "missing", ""},
	}
	for _, tc := range cases {
		got, err := applyFilter(tc.in, Filter{Name: filterQuerystring, Args: []string{tc.param}})
		if err != nil {
			t.Fatalf("querystring(%q): %v", tc.in, err)
		}
		if got != tc.want {
			t.Errorf("querystring(%q,%q) = %q, want %q", tc.in, tc.param, got, tc.want)
		}
	}
	if _, err := applyFilter("x", Filter{Name: filterQuerystring}); err == nil {
		t.Error("expected error with no param arg")
	}
}

func TestApplyFiltersChain(t *testing.T) {
	// regexp to pull the id, then prepend to build a magnet-ish string.
	out, err := applyFilters("dl.php?t=999", []Filter{
		{Name: filterQuerystring, Args: []string{"t"}},
		{Name: filterPrepend, Args: []string{"magnet:?xt=urn:btih:"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if out != "magnet:?xt=urn:btih:999" {
		t.Errorf("chain = %q", out)
	}
}

func TestParseSize(t *testing.T) {
	// Computed at runtime so fractional sizes match the truncation parseSize does.
	gib := func(f float64) int64 { return int64(f * float64(int64(1)<<30)) }
	cases := []struct {
		in   string
		want int64
	}{
		{"1.46 GB", gib(1.46)},
		{"700 MB", 700 * (1 << 20)},
		{"512 KB", 512 * (1 << 10)},
		{"2 GB", 2 << 30},
		{"1024", 1024},
		{"1 234 567", 1234567},
		{"", 0},
		{"garbage", 0},
		{"1.5 ГБ", gib(1.5)},
	}
	for _, tc := range cases {
		if got := parseSize(tc.in); got != tc.want {
			t.Errorf("parseSize(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestParseVideoBitrate(t *testing.T) {
	cases := []struct {
		in   string
		want int
	}{
		// Real Kinozal format.
		{"<b>Видео:</b> MPEG-H HEVC, 31.9 Мбит/с, 3840x2160, 23.976 кадр/с, 10 бит", 31900},
		{"Видео: AVC, 8 500 Кбит/с", 8500},
		{"Видео: x265, 12,5 Мбит/с, 1920x1080", 12500},
		{"Видео: HEVC, 25 mbps", 25000},
		// No video line / no bitrate → 0.
		{"Аудио: AC3, 6 ch, 448 Кбит/с", 0},
		{"", 0},
		{"Видео: HEVC, 3840x2160", 0},
	}
	for _, tc := range cases {
		if got := parseVideoBitrate(tc.in); got != tc.want {
			t.Errorf("parseVideoBitrate(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestAtoiOr(t *testing.T) {
	cases := map[string]int{
		"42":    42,
		"1,234": 1234,
		"  7  ": 7,
		"":      0,
		"abc":   0,
	}
	for in, want := range cases {
		if got := atoiOr(in, 0); got != want {
			t.Errorf("atoiOr(%q) = %d, want %d", in, got, want)
		}
	}
}
