// SPDX-FileCopyrightText: 2026 TorrPlay
// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package database

import (
	"encoding/json"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/tri3gubki/palinkacore/internal/api"
)

type DatabaseInterface interface {
	CreateTorrent(*api.Torrent) error
	GetTorrents() ([]*api.Torrent, error)
	GetTorrent(metainfo.Hash) (*api.Torrent, error)
	UpdateTorrent(*api.Torrent) error
	DeleteTorrent(metainfo.Hash) error
	IsPosterUsed(string) (bool, error)

	GetSettings() (*api.Settings, error)
	UpdateSettings(*api.Settings) error

	GetHistory() (map[string]json.RawMessage, error)
	GetHistoryEntry(string) (json.RawMessage, error)
	SetHistoryEntry(string, []byte) error

	// Cross-device state (P4): opaque name→JSON store for synced client state
	// (continue-watching positions, favorites). Separate bucket from history.
	GetState() (map[string]json.RawMessage, error)
	GetStateEntry(string) (json.RawMessage, error)
	SetStateEntry(string, []byte) error
	// Server-side cache blobs (never served to clients): warm-start data.
	GetServerCache(string) ([]byte, error)
	SetServerCache(string, []byte) error

	// Downloads metadata: opaque infohash→JSON store for TMDB poster/title/season
	// data, so the "Downloads" UI shows correct artwork on any device (not just
	// the one that started the download). DeleteTorrent cascades the entry.
	GetDownloadsMeta() (map[string]json.RawMessage, error)
	SetDownloadsMeta(string, []byte) error
	DeleteDownloadsMeta(string) error

	GetJWTSecret() (string, error)
}
