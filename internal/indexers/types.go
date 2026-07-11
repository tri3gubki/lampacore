// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

// Package indexers defines a provider-agnostic torrent search abstraction.
//
// A Provider is a single search backend (Cardigann definition — Kinozal;
// jacred-клиент — mytracker). The Aggregator fans a Query out to many
// providers concurrently, then merges, de-duplicates and ranks their results.
//
// Domain types here are intentionally decoupled from the generated OpenAPI
// types: the controller maps between them at the HTTP boundary, keeping this
// package reusable and trivially unit-testable.
package indexers

import (
	"context"
	"time"
)

// Query is a normalized search request fanned out to providers.
type Query struct {
	// Text is the free-text search query.
	Text string
	// Type is an optional search-type hint ("search", "tvsearch", "moviesearch").
	Type string
	// Categories are Newznab/Torznab numeric category IDs.
	Categories []string
	// Anim marks animation/anime — such titles live in SEPARATE tracker
	// categories, so a provider must NOT constrain results to its series/movie
	// category (they'd be excluded). Set from the frontend (TMDB genre 16 / ja).
	Anim bool
}

// Result is a single normalized torrent release.
type Result struct {
	Title string
	// ID is the tracker's internal release/topic id (e.g. Kinozal details.php?id=N,
	// RuTracker viewtopic.php?t=N). Used to fetch the actual .torrent file on
	// download (Fix C: instant metadata instead of magnet/DHT resolution).
	ID      string
	Indexer string
	// TorrentSrcIndexer/ID — НАТИВНЫЙ (indexer, id) для скачивания настоящего
	// .torrent, когда победитель дедупа — фолбэк-копия (mytracker), а
	// проигравший нативный дубль знал tracker-id (mergeDup переносит его сюда,
	// иначе «Скачать» уходил в magnet/DHT). Пусто → используются Indexer/ID.
	TorrentSrcIndexer string
	TorrentSrcID      string
	// Indexers — ВСЕ трекеры, у которых нашёлся этот релиз (тот же info_hash):
	// kinozal часто перезаливает rutracker-раздачи тем же торрентом, дедуп
	// оставляет одну копию — но клиент должен видеть обе принадлежности
	// (вкладки трекеров) и лучший замер сидеров. Пусто = только Indexer.
	Indexers []string
	InfoHash string // lowercase hex (v1), when known
	// Magnet is a magnet URI or an http(s) URL to a .torrent file; both are
	// accepted downstream by the torrent engine.
	Magnet      string
	SizeBytes   int64
	Seeders     int
	Leechers    int
	PublishDate time.Time
	Categories  []string
	// VideoBitrateKbps is the exact video-stream bitrate parsed from the
	// tracker's detail page (MediaInfo); 0 when unknown. Lets the client rank by
	// real picture bitrate instead of size÷runtime estimates.
	VideoBitrateKbps int
	// TorStatus — статус модерации RuTracker (mytracker: 2/10 = проверено,
	// прочие ненулевые — не проверено/сомнительно); 0 = неизвестно (kinozal
	// и др. источники без статуса). Клиент мягко штрафует не-проверенные.
	TorStatus int
	// Fallback marks a result coming from a SECONDARY/cache source (the self-hosted
	// or public JacRed aggregate) rather than a live native tracker. On dedupe, a
	// live (non-fallback) copy of the same release ALWAYS wins — its seeders are
	// fresh, whereas the cache may be hours/days stale. So JacRed only fills in
	// releases the live trackers didn't return (gaps, or a tracker that failed).
	Fallback bool
}

// Provider is a single search source.
type Provider interface {
	// ID returns the unique configured identifier of this source.
	ID() string
	// Search runs a query and returns normalized results.
	Search(ctx context.Context, q Query) ([]Result, error)
}

// TorrentDownloader is an OPTIONAL capability: a provider that can fetch the
// actual .torrent file for a release id, through its authenticated session.
// Type-asserted at download time (Fix C) — providers without it just fall back
// to the magnet. Returns the raw .torrent (bencode) bytes.
type TorrentDownloader interface {
	DownloadTorrent(ctx context.Context, id string) ([]byte, error)
}

// SourceStatus carries per-provider diagnostics for one aggregated search.
type SourceStatus struct {
	ID           string
	ResultsCount int
	Elapsed      time.Duration
	Err          error
}

// Response is the aggregated outcome of a search.
type Response struct {
	Results []Result
	Sources []SourceStatus
}
