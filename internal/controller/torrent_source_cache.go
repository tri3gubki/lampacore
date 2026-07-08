// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package controller

import (
	"strings"
	"sync"
	"time"
)

// torrent_source_cache remembers, per info hash, which tracker (indexer) + release
// id a search result came from. On "download" the add handler looks this up to
// fetch the REAL .torrent file via the tracker session (Fix C) — adding it with
// metadata is instant, instead of resolving a bare magnet over DHT (~30s).
//
// Package-level (single Controller per process), mirroring the aggregator's
// searchCache. Best-effort: a miss (expired / never searched) just falls back to
// the magnet path, so nothing breaks.

type torrentSource struct {
	indexer string
	id      string
}

type tsCacheEntry struct {
	src torrentSource
	exp time.Time
}

var (
	tsCache    sync.Map // lowercase-hex info hash -> tsCacheEntry
	tsCacheTTL = 30 * time.Minute
)

// rememberTorrentSource records hash -> {indexer, id}. No-op on missing parts.
func rememberTorrentSource(infohash, indexer, id string) {
	if infohash == "" || indexer == "" || id == "" {
		return
	}
	tsCache.Store(strings.ToLower(infohash), tsCacheEntry{
		src: torrentSource{indexer: indexer, id: id},
		exp: time.Now().Add(tsCacheTTL),
	})
}

// lookupTorrentSource returns the remembered {indexer, id} for a hash, or false
// if absent/expired.
func lookupTorrentSource(infohash string) (torrentSource, bool) {
	key := strings.ToLower(infohash)
	v, ok := tsCache.Load(key)
	if !ok {
		return torrentSource{}, false
	}
	e := v.(tsCacheEntry)
	if time.Now().After(e.exp) {
		tsCache.Delete(key)
		return torrentSource{}, false
	}
	return e.src, true
}
