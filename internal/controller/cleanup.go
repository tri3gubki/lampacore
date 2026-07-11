// SPDX-FileCopyrightText: 2026 TorrPlay
// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package controller

import "time"

func (c *Controller) startTorrentCleanup() {
	c.torrentTracker.cleanupTicker = time.NewTicker(5 * time.Minute)
	defer c.torrentTracker.cleanupTicker.Stop()

	for {
		select {
		case <-c.torrentTracker.cleanupTicker.C:
			c.cleanupExpiredTorrents()
		case <-c.torrentTracker.cleanupDone:
			return
		}
	}
}

func (c *Controller) startPosterCleanup() {
	c.posterCleanupTicker = time.NewTicker(posterCleanupInterval)
	defer c.posterCleanupTicker.Stop()

	for {
		select {
		case <-c.posterCleanupTicker.C:
			c.cleanupUnusedPosters()
		case <-c.posterCleanupDone:
			return
		}
	}
}

func (c *Controller) cleanupUnusedPosters() {
	c.posterOpMu.Lock()
	defer c.posterOpMu.Unlock()

	ids, err := c.images.ListIDs()
	if err != nil {
		c.logger.Error("failed to list image ids", "err", err)
		return
	}

	for _, id := range ids {
		isUsed, err := c.db.IsPosterUsed(id)
		if err != nil {
			c.logger.Error("failed to check if poster is used", "err", err)
			continue
		}

		if !isUsed {
			if err := c.images.Delete(&id); err != nil {
				c.logger.Error("failed to delete unused poster", "err", err)
			} else {
				c.logger.Debug("deleted unused poster", "poster id", id)
			}
		}
	}
}

func (c *Controller) cleanupExpiredTorrents() {
	// Janitor онлайн-кеша: 48ч TTL (удаление с файлами). Берёт c.mu сам,
	// поэтому строго ДО захвата torrentTracker.mu: обратный порядок — это
	// ABBA-дедлок со встречным GetTorrent (держит c.mu.RLock и через
	// addTorrentByHash→loadTorrentSpec берёт torrentTracker.mu).
	// Порядок локов в контроллере: c.mu → torrentTracker.mu, никогда наоборот.
	c.cleanupWatchCache()

	c.torrentTracker.mu.Lock()
	defer c.torrentTracker.mu.Unlock()

	c.logger.Debug("cleanup expired torrents", "total", len(c.torrentTracker.torrents))
	now := time.Now()

	for ih, lastUsedAt := range c.torrentTracker.torrents {
		sub := now.Sub(lastUsedAt)
		// Эфемерный просмотр живёт в клиенте все 48ч и СИДИРУЕТ — его из
		// клиента не выгружаем, удалит janitor вместе с файлами.
		if c.isWatchTorrent(ih) {
			continue
		}
		// Живой стрим-ридер (непрерывный плейбек >3ч без новых Range-запросов,
		// ActivePeers может быть 0) — дроп рвал просмотр посреди фильма (S5).
		if c.hasActiveStream(ih) {
			continue
		}
		if sub > c.torrentTracker.ttl {
			c.logger.Debug("mark torrent as expired", "hash", ih, "age", sub)
			delete(c.torrentTracker.torrents, ih)
			if to, ok := c.client.Torrent(ih); ok {
				if to.Stats().ActivePeers == 0 {
					go func() {
						to.Drop()
						<-to.Closed()
						c.logger.Debug("dropped torrent", "hash", ih, "age", sub)
					}()
				}
			}
		}
	}
}
