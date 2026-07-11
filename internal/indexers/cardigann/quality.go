// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

// Cheap title-based quality gates, mirrored from the frontend's hard-drop logic
// (palinka-source/src/interaction/torrents_modal/{shared,release}.js). Used by the
// magnet/bitrate resolver to skip releases the frontend would never show BEFORE
// spending a per-row tracker request on them:
//   - isTrashTitle: cam/screener rips (mirror of shared.js TRASH_TAGS_RE)
//   - isDiscImage:  full disc images / ISO (mirror of release.js isDiscImage) —
//     not a single playable file, the player can't open them.
//   - qualityKey == "": the frontend would drop the release (no detectable
//     quality — no resolution AND no known source, or 1080p+HDR), so it is
//     invisible; resolving it is pure waste. qualityKey mirrors detectQuality
//     exactly, incl. the "bare premium/HD source → 720" Шрек fix, so the gate
//     never skips a row the frontend would actually show.
//   - source-tier floor: junk sources (webrip/hdtv/dvd/hdrip) are skipped when a
//     PREMIUM source (remux/bluray/webdl) exists in the SAME quality bucket — the
//     premium dominates, the junk is redundant (mirror of bucketize source floor).
//
// All run on the search-listing title only (no extra requests). These mirror
// release.js resolution()/source()/isHDR()/isSD() and shared.js detectQuality().
//
// ⚠️ MIRROR CONTRACT: these detectors are duplicated in the frontend
// (palinka-source release.js/shared.js). Editing one side WITHOUT the other causes
// silent recall loss or junk in results. After any change here, change the JS
// twin and run BOTH parity checks:
//
//	go test ./internal/indexers/cardigann
//	node tools/detector-parity.mjs   (in the palinka-source repo)
package cardigann

import (
	"regexp"
	"strings"
)

var (
	reTrashTags = regexp.MustCompile(`(?i)\b(cam|hdcam|ts|hdts|hdtc|tc|telesync|telecine|workprint|screener|dvdscr)\b`)

	// isDiscImage stages (applied to a lower-cased title):
	reSingleRemux  = regexp.MustCompile(`remux`)                         // BD-Remux = single mkv
	reSingleRip    = regexp.MustCompile(`(blu-?ray|bd|dvd|hd)[\s-]*rip`) // *Rip = single file (incl. "Blu-Ray Rip", "BD Rip")
	reSingleWeb    = regexp.MustCompile(`web[\s-]*(dl|rip)`)             // WEB-DL/WEBRip (incl. "WEB DL")
	reDiscExplicit = regexp.MustCompile(`\biso\b|bdmv|video_?ts`)        // explicit disc image
	reDiscMarkers  = regexp.MustCompile(`blu-?ray\s*disc|full\s*blu-?ray|complete\s*blu-?ray|bd[\s-]?(25|50|66|100)|uhd\s*bd|dvd-?(5|9|video)`)
	reBareBluray   = regexp.MustCompile(`blu-?ray`) // bare "Blu-Ray" format = full disc (Kinozal/RuTracker convention)
	// Программный энкодер (x264/x265/AV1) при голом Blu-Ray = сцен-РИП одним
	// файлом («1080p BluRay x264-GROUP»), не диск. HEVC/AVC без «x» бывают и
	// на этикетке полного диска. Зеркало: release.js isDiscImage (R7).
	reBlurayEncoder = regexp.MustCompile(`\bx26[45]\b|\bav1\b`)

	// Resolution / HDR / SD — mirror of release.js resolution()/isHDR()/isSD().
	reRes2160 = regexp.MustCompile(`(^|[^a-z0-9])(2160p?|4k|uhd)([^a-z0-9]|$)`)
	reRes1080 = regexp.MustCompile(`(^|[^a-z0-9])1080[pi]?([^a-z0-9]|$)`)
	reRes720  = regexp.MustCompile(`(^|[^a-z0-9])720[pi]?([^a-z0-9]|$)`)
	reRes480  = regexp.MustCompile(`(^|[^a-z0-9])480[pi]?([^a-z0-9]|$)`)
	reHDR     = regexp.MustCompile(`hdr10\+?|\bhdr\b|\bhlg\b|dolby[\s.]?vision|\bdovi\b|\bdv\b`)
	// reNegHDR strips an explicit "no/без HDR" mention before testing reHDR, so a
	// title that says it has NO HDR isn't credited as HDR (mirror of release.js).
	// Leading boundary is [^…] (incl. Cyrillic) — Go RE2 \b is ASCII-only, so
	// \bбез never matches. $1 preserves that boundary char on replace.
	reNegHDR = regexp.MustCompile(`(^|[^0-9a-zа-яё])(no|non|без|нет)[\s-]+hdr(10\+?|plus)?\b`)
	// web-?dl-?rip убран (2026-07-02, зеркало release.js): WEB-DLRip — HD-рип, не SD.
	reSDSrc = regexp.MustCompile(`dvd-?rip|dvd-?remux|\bdvd\b|sat-?rip|tv-?rip|vhs|dvb-?rip|hdtv-?rip|sd-?rip`)

	// Source type — mirror of release.js source() (FIRST-MATCH-WINS order).
	reSrcRemux  = regexp.MustCompile(`remux`)
	reSrcBluray = regexp.MustCompile(`blu-?ray|bdremux|bdrip|\bbd\b`)
	reSrcWebdl  = regexp.MustCompile(`web-?dl`)
	reSrcWebrip = regexp.MustCompile(`web-?rip`)
	reSrcHdtv   = regexp.MustCompile(`hdtv`)
	reSrcDvd    = regexp.MustCompile(`dvdrip|\bdvd\b`)
	reSrcHdrip  = regexp.MustCompile(`hdrip`)
)

// normTitle lowercases and folds ё→е (mirror of release.js norm).
func normTitle(s string) string {
	return strings.ReplaceAll(strings.ToLower(s), "ё", "е")
}

// isTrashTitle reports a cam/screener-grade rip the frontend always drops.
func isTrashTitle(title string) bool {
	return reTrashTags.MatchString(title)
}

// isDiscImage reports a full disc image / ISO (not a single playable file).
// Single-file sources (Remux / *Rip / WEB-DL) are explicitly NOT discs.
func isDiscImage(title string) bool {
	t := normTitle(title)
	switch {
	case reSingleRemux.MatchString(t):
		return false
	case reSingleRip.MatchString(t):
		return false
	case reSingleWeb.MatchString(t):
		return false
	case reDiscExplicit.MatchString(t):
		return true
	case reDiscMarkers.MatchString(t):
		return true
	case reBareBluray.MatchString(t) && reBlurayEncoder.MatchString(t):
		return false // сцен-имя BluRay + x264/x265/AV1 = рип (R7)
	case reBareBluray.MatchString(t):
		return true
	default:
		return false
	}
}

// releaseSource returns the source type (mirror of release.js source(), first
// match wins): remux/bluray/webdl/webrip/hdtv/dvd/hdrip, or "" when unknown.
func releaseSource(title string) string {
	t := normTitle(title)
	switch {
	case reSrcRemux.MatchString(t):
		return "remux"
	case reSrcBluray.MatchString(t):
		return "bluray"
	case reSrcWebdl.MatchString(t):
		return "webdl"
	case reSrcWebrip.MatchString(t):
		return "webrip"
	case reSrcHdtv.MatchString(t):
		return "hdtv"
	case reSrcDvd.MatchString(t):
		return "dvd"
	case reSrcHdrip.MatchString(t):
		return "hdrip"
	default:
		return ""
	}
}

// isPremiumSource: remux/bluray/webdl — the tiers we never floor against each
// other (a quality↔size tradeoff the user picks among).
func isPremiumSource(title string) bool {
	switch releaseSource(title) {
	case "remux", "bluray", "webdl":
		return true
	}
	return false
}

// isJunkSource: webrip/hdtv/dvd/hdrip — dropped when a premium source shares the
// same quality bucket (the premium dominates; mirror of the frontend floor).
func isJunkSource(title string) bool {
	switch releaseSource(title) {
	case "webrip", "hdtv", "dvd", "hdrip":
		return true
	}
	return false
}

// hasHDR reports HDR/DV presence on a normalized title, ignoring an explicit
// "no/без HDR" mention (so a 2160p release marked "No HDR" buckets as 4k, not
// 4khdr). Mirror of release.js isHDR().
func hasHDR(t string) bool {
	return reHDR.MatchString(reNegHDR.ReplaceAllString(t, "$1"))
}

// qualityKey is the frontend bucket key (mirror of shared.js detectQuality):
// "4khdr"/"4k"/"1080"/"720"/"sd", or "" when the frontend would drop the release
// (no detectable quality). MUST match detectQuality so the resolve gate stays a
// strict subset of what the frontend shows:
//   - 1080p + HDR → "" : the frontend drops "1080p HDR" (fake/tonemap), so the
//     gate skips resolving it (was "1080" — wasted resolves on hidden rows).
//   - no resolution tag but a premium/HD SOURCE (remux/bluray/webdl/webrip/
//     hdrip/hdtv) → "720" : the frontend's "BDRip без res → HD class" (Шрек) fix
//     shows these, so the gate MUST resolve them (was "" — silent recall loss on
//     bare "BDRip"/"BDRemux"/"WEB-DL" rows without a 1080p/720p tag).
func qualityKey(title string) string {
	t := normTitle(title)
	// Remux/BDRemux («BluRay в одном mkv», без перекодирования) → ОТДЕЛЬНЫЙ бакет
	// "remux", ВНЕ разрешений (зеркало shared.js detectQuality). SD-remux (DVD-Remux)
	// сюда НЕ относим — он уйдёт в "sd" ниже. BDRip (сжатый рип) — обычный, не remux.
	if releaseSource(title) == "remux" && !reSDSrc.MatchString(t) {
		return "remux"
	}
	switch {
	case reRes2160.MatchString(t):
		if hasHDR(t) {
			return "4khdr"
		}
		return "4k"
	case reRes1080.MatchString(t):
		if hasHDR(t) {
			return "" // 1080p+HDR dropped by the frontend
		}
		return "1080"
	case reRes720.MatchString(t):
		return "720"
	case reRes480.MatchString(t):
		return "sd"
	}
	if reSDSrc.MatchString(t) { // SD source (DVDRip/SATRip/…) without a res tag
		return "sd"
	}
	// No resolution and not SD: classify by source like detectQuality's fallback.
	switch releaseSource(title) {
	case "remux", "bluray", "webdl", "webrip", "hdrip", "hdtv":
		return "720"
	}
	return ""
}
