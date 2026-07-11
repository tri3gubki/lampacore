// SPDX-FileCopyrightText: 2026 TorrPlay
// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package controller

import (
	"context"
	"net/http"
	"net/url"
	"path"
	"time"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/tri3gubki/palinkacore/internal/images"
	"github.com/tri3gubki/palinkacore/internal/utils"
)

func (c *Controller) buildPosterUrl(r *http.Request, id string) *string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	posterURL := url.URL{
		Scheme: scheme,
		Host:   r.Host,
	}

	data, err := c.images.Get(id)
	if err != nil {
		return nil
	}
	contentType := http.DetectContentType(data)
	ext, ok := images.ImageTypes[contentType]
	if ok {
		posterURL.Path = path.Join(c.postersPath, id+ext)
	} else {
		posterURL.Path = path.Join(c.postersPath, id)
	}
	s := posterURL.String()

	return &s
}

func (c *Controller) handlePosterUpdate(ih metainfo.Hash, url string) {
	defer c.posterUpdatesWG.Done()
	// Parent = shutdownCtx: на Controller.Shutdown все in-flight poster
	// загрузки получают cancel и выходят из DownloadImageData без ждать
	// imageDownloadTimeout-секунд (раньше: context.Background — Shutdown
	// возвращался, а goroutine ещё минуту качала и потом писала в БД,
	// которая уже могла быть закрыта).
	ctx, cancel := context.WithTimeout(c.shutdownCtx, imageDownloadTimeout)
	defer cancel()

	data, err := c.images.DownloadImageData(ctx, url)
	if err != nil {
		c.logger.Debug("error downloading poster image", "error", err)
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	c.posterOpMu.Lock()
	defer c.posterOpMu.Unlock()

	imageID, err := c.images.SaveData(data)
	if err != nil {
		c.logger.Debug("error saving poster image", "error", err)
		return
	}

	// Get the torrent to avoid overwriting recent user changes.
	t, err := c.db.GetTorrent(ih)
	if err != nil {
		c.logger.Error("failed to get torrent", "hash", ih, "error", err)
		return
	}

	// If the poster is the same, do nothing.
	if t.Poster != nil && imageID != nil && *t.Poster == *imageID {
		return
	}

	t.Poster = imageID
	t.UpdatedAt = utils.Ptr(time.Now())

	if err := c.db.UpdateTorrent(t); err != nil {
		c.logger.Error("failed to update torrent poster", "hash", ih, "error", err)
		return
	}

	c.logger.Debug("successfully updated torrent poster", "hash", ih)
}
