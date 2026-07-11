// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package cardigann

import "testing"

func TestIsTrashTitle(t *testing.T) {
	// Word-bounded standalone tags (mirror of frontend TRASH_TAGS_RE). Note: a
	// glued token like "CAMRip" is NOT matched — same as the frontend, so the
	// backend gate never drops a row the frontend would keep.
	trash := []string{
		"Дюна 2024 CAM 1080p",
		"Movie 2024 / HDTS",
		"Film TS 720p",
		"Some Movie 2024 HDCAM",
		"Кино / TELESYNC / 2024",
		"Title DVDSCR",
		"Movie 2024 TELECINE",
	}
	for _, s := range trash {
		if !isTrashTitle(s) {
			t.Errorf("isTrashTitle(%q) = false, want true", s)
		}
	}
	clean := []string{
		"Дюна: Часть вторая / 2024 / WEB-DL (2160p)",
		"Film 2024 BDRip 1080p", // "rip" not a trash tag
		"Movie 2024 Blu-Ray Remux",
		"Tsunami 2024 WEB-DL", // "ts" word-bounded, must not match "tsunami"
		"Artist 2024 1080p",
		"CAMRip 1080p", // glued — NOT matched (mirrors frontend)
	}
	for _, s := range clean {
		if isTrashTitle(s) {
			t.Errorf("isTrashTitle(%q) = true, want false", s)
		}
	}
}

func TestReleaseSource(t *testing.T) {
	cases := map[string]string{
		"Дюна / UHD BDRemux 2160p, HDR10": "remux",
		"Movie 2024 BDRip 1080p":          "bluray",
		"Show / Blu-Ray (2160p)":          "bluray",
		"Film 2024 WEB-DL 2160p":          "webdl",
		"Film 2024 WEBRip 1080p":          "webrip",
		"Show / HDTV 1080p":               "hdtv",
		"Old 2010 DVDRip":                 "dvd",
		"Old 2010 HDRip":                  "hdrip",
		"Movie 2024 1080p HEVC":           "",      // no source tag
		"Film 2024 WEB-DLRip 1080p":       "webdl", // mirrors frontend: /web-?dl/ wins over rip
	}
	for title, want := range cases {
		if got := releaseSource(title); got != want {
			t.Errorf("releaseSource(%q) = %q, want %q", title, got, want)
		}
	}
	if !isPremiumSource("X WEB-DL 2160p") || isPremiumSource("X WEBRip 1080p") {
		t.Error("isPremiumSource: webdl should be premium, webrip not")
	}
	if !isJunkSource("X WEBRip 1080p") || isJunkSource("X Remux 2160p") {
		t.Error("isJunkSource: webrip should be junk, remux not")
	}
}

func TestQualityKey(t *testing.T) {
	cases := map[string]string{
		"Дюна / 2024 / WEB-DL 2160p, HDR10, Dolby Vision": "4khdr",
		"Дюна / UHD BDRemux 2160p":                        "remux", // remux → отдельный бакет (вне разрешения)
		"Movie 2024 Remux 1080p HDR10":                    "remux", // remux независимо от HDR/разрешения
		"Old 2010 / DVD-Remux":                            "sd",    // SD-remux НЕ в "remux", → sd
		"Movie 2024 WEB-DL (1080p)":                       "1080",
		"Show 2024 BDRip 720p":                            "720", // BDRip (сжатый) — обычный, НЕ remux
		"Old 2010 / 480p":                                 "sd",
		"Old 2010 / DVDRip":                               "sd",  // isSD fallback
		"Film / WEB-DLRip-AVC":                            "720", // WEB-DLRip = HD rip tier, NOT sd (2026-07-02)
		"Интерстеллар / 2014 / BDRip":                     "720", // no res, bluray source -> HD class (mirror detectQuality)
		"Фильм / 2024 / WEB-DL":                           "720", // bare WEB-DL, no res -> HD class
		"Movie 2024 (some release)":                       "",    // no res, no known source -> invisible
		"Movie 2024 2160p No HDR":                         "4k",  // "No HDR" must NOT count as HDR (1.2)
		"Movie 2024 2160p без HDR":                        "4k",
		"Movie 2024 2160p HDR10":                          "4khdr",
		"Movie 2024 1080p HDR10":                          "", // 1080p+HDR dropped by the frontend
	}
	for title, want := range cases {
		if got := qualityKey(title); got != want {
			t.Errorf("qualityKey(%q) = %q, want %q", title, got, want)
		}
	}
}

func TestIsDiscImage(t *testing.T) {
	discs := []string{
		"Дюна / 2024 / 4K HEVC HDR / Blu-Ray (2160p)",
		"Movie 2024 BDMV",
		"Film / ISO / UHD BD",
		"Кино / Full Blu-Ray",
		"Title / DVD-Video",
		"X / BD66",
	}
	for _, s := range discs {
		if !isDiscImage(s) {
			t.Errorf("isDiscImage(%q) = false, want true", s)
		}
	}
	single := []string{
		"Дюна / 2024 / Blu-Ray Remux (2160p)", // remux = single file
		"Movie 2024 BDRip (1080p)",            // rip = single file
		"Film 2024 WEB-DL (2160p)",
		"Show 2024 WEBRip",
		"Movie 2024 HDRip",
		"Plain 2024 1080p HEVC",
		"Movie 2024 Blu-Ray Rip 1080p", // space before Rip — still a single file, NOT a disc (1.1)
		"Film 2024 BD Rip 720p",        // "BD Rip" with space
		"Show 2024 WEB DL 2160p",       // "WEB DL" with space
		// R7: сцен-имя — голый BluRay + программный энкодер (x264/x265) = рип.
		"Оппенгеймер / Oppenheimer (2023) 1080p BluRay x264-SPARKS",
		"Movie (2022) 2160p BluRay x265 10bit",
	}
	for _, s := range single {
		if isDiscImage(s) {
			t.Errorf("isDiscImage(%q) = true, want false", s)
		}
	}
}
