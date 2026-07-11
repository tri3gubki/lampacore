// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package controller

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/tri3gubki/palinkacore/internal/api"
	"github.com/tri3gubki/palinkacore/internal/indexers"
	"github.com/tri3gubki/palinkacore/internal/utils"
)

// torrentFileFetchTimeout bounds the per-add .torrent download so a slow tracker
// can't hang the request — on timeout we fall back to the magnet.
const torrentFileFetchTimeout = 15 * time.Second

// backgroundAddTimeout bounds the whole background add (metadata resolution +
// persist). Generous because it runs off the request path (Fix A) — even a slow
// magnet/DHT resolve no longer blocks the user.
const backgroundAddTimeout = 120 * time.Second

// addTorrentBackground performs the full add (fetch/resolve metadata → persist to
// DB) OFF the HTTP request path (Fix A), so POST /torrents/add returns instantly
// instead of blocking up to 30s on GotInfo. Uses context.Background (the request
// context is cancelled the moment we respond). Errors are logged, not surfaced —
// the magnet was already validated synchronously by the caller.
func (c *Controller) addTorrentBackground(magnet, category string) {
	ctx, cancel := context.WithTimeout(context.Background(), backgroundAddTimeout)
	defer cancel()

	to, err := c.addTorrentSmart(ctx, magnet, api.File)
	if err != nil {
		c.logger.Error("background add: failed to load torrent", "err", err)
		return
	}

	select {
	case <-to.GotInfo():
	case <-ctx.Done():
		c.logger.Warn("background add: timeout waiting for metadata", "magnet", magnet)
		to.Drop()
		<-to.Closed()
		return
	}

	req := api.TorrentAdd{Magnet: &magnet, Storage: utils.Ptr(api.File)}
	if category != "" {
		req.Category = &category
	}

	c.mu.Lock()
	_, err = c.createTorrentInDBLocked(to, req)
	c.mu.Unlock()

	to.Drop()
	<-to.Closed()

	if err != nil {
		var apiErr api.Error
		if !errors.As(err, &apiErr) || apiErr.Code != http.StatusConflict {
			c.logger.Error("background add: failed to persist torrent", "err", err)
			return
		}
	}

	// Wake the background downloader NOW so it re-adds + starts downloading (and
	// creates the file on disk → card appears) within ~1s, instead of waiting up
	// to checkInterval (20s) for the next tick.
	c.downloader.Kick()
}

// addTorrentSmart adds a torrent preferring the REAL .torrent file fetched from
// the originating tracker (Fix C): adding WITH the info dict makes to.GotInfo()
// instant, instead of resolving a bare magnet over DHT (~30s; unreliable for
// private trackers). Falls back to the magnet whenever the .torrent can't be
// fetched/parsed — so behaviour never regresses.
func (c *Controller) addTorrentSmart(ctx context.Context, magnet string, storageType api.TorrentStorage) (*torrent.Torrent, error) {
	if mi, ok := c.fetchTorrentFile(ctx, magnet); ok {
		to, err := c.loadTorrentFromMeta(mi, storageType)
		if err == nil {
			c.logger.Debug("added torrent via fetched .torrent (instant metadata)")
			return to, nil
		}
		c.logger.Warn("add via fetched .torrent failed, falling back to magnet", "err", err)
	}
	return c.addTorrentByMagnet(magnet, storageType)
}

// fetchTorrentFile resolves the magnet's hash to {indexer, id} (from the search
// cache) and downloads the actual .torrent through that provider's session.
// Returns (metainfo, true) on success, (nil, false) on any miss/error.
func (c *Controller) fetchTorrentFile(ctx context.Context, magnet string) (*metainfo.MetaInfo, bool) {
	mv2, err := metainfo.ParseMagnetV2Uri(magnet)
	if err != nil || !mv2.InfoHash.Ok || mv2.InfoHash.Value.IsZero() {
		return nil, false
	}
	hash := mv2.InfoHash.Value.HexString()

	src, ok := lookupTorrentSource(hash)
	if !ok {
		return nil, false // never searched / expired → magnet path
	}

	p := c.providerForIndexer(src.indexer)
	if p == nil {
		return nil, false
	}
	dl, ok := p.(indexers.TorrentDownloader)
	if !ok {
		return nil, false // provider has no .torrent download capability
	}

	fctx, cancel := context.WithTimeout(ctx, torrentFileFetchTimeout)
	defer cancel()

	data, err := dl.DownloadTorrent(fctx, src.id)
	if err != nil {
		c.logger.Warn("fetch .torrent failed, falling back to magnet",
			"indexer", src.indexer, "id", src.id, "err", err)
		return nil, false
	}

	mi, err := metainfo.Load(bytes.NewReader(data))
	if err != nil {
		c.logger.Warn("parse fetched .torrent failed, falling back to magnet", "err", err)
		return nil, false
	}
	return mi, true
}

// providerForIndexer returns the LIVE Cardigann provider for a configured
// source id (через providerCache — та же залогиненная сессия, что у поиска),
// or nil if absent / not Cardigann.
func (c *Controller) providerForIndexer(id string) indexers.Provider {
	c.mu.RLock()
	sources := c.settings.SearchSources
	c.mu.RUnlock()
	if sources == nil {
		return nil
	}
	for _, s := range *sources {
		if s.ID != id {
			continue
		}
		if s.Type == api.Cardigann {
			return c.providerForSource(s)
		}
		return nil
	}
	return nil
}
