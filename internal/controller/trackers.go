// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

// trackers.go — устойчивое управление доп-трекерами раздач.
//
// Доп-трекеры добавляются к каждой раздаче поверх тех, что уже в магнете —
// больше анонсов → находим больше пиров → выше скорость скачивания И больше
// исходящих раздач (мы дозваниваемся до пиров, найденных через эти трекеры).
// Это работает даже без проброса порта (раздача по исходящим соединениям).
//
// Раньше список тянулся ОДИН раз на старте из одного источника с таймаутом 5с:
// один провал фетча — и торренты оставались без доп-трекеров до рестарта, а к
// уже запущенным (долгоживущим «Скачать») новые трекеры не доезжали вовсе.
// Здесь: вшитый fallback (всегда непустой список) + периодический рефреш с
// дотягиванием свежих трекеров к живым торрентам через AddTrackers.
package controller

import (
	"strings"
	"time"
)

// trackerRefreshInterval — как часто перечитываем live-список и дотягиваем его
// к уже запущенным торрентам.
const trackerRefreshInterval = 6 * time.Hour

// fallbackTrackers — вшитый список стабильных публичных трекеров. Используется,
// когда live-фетч (ngosang) недоступен на старте, и подмешивается к live-списку
// (дедуп). Гарантирует, что доп-трекеры есть всегда, даже без сети на старте.
var fallbackTrackers = []string{
	"udp://tracker.opentrackr.org:1337/announce",
	"udp://open.tracker.cl:1337/announce",
	"udp://open.stealth.si:80/announce",
	"udp://tracker.torrent.eu.org:451/announce",
	"udp://exodus.desync.com:6969/announce",
	"udp://explodie.org:6969/announce",
	"udp://tracker.dler.org:6969/announce",
	"udp://opentracker.i2p.rocks:6969/announce",
	"udp://tracker.moeking.me:6969/announce",
	"udp://tracker1.bt.moack.co.kr:80/announce",
	"udp://tracker.openbittorrent.com:6969/announce",
	"https://tracker.tamersunion.org:443/announce",
}

// mergeDedupTrackers объединяет несколько списков в один, выкидывая пустые и
// повторы (по URL), сохраняя порядок первого вхождения.
func mergeDedupTrackers(lists ...[]string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, l := range lists {
		for _, u := range l {
			u = strings.TrimSpace(u)
			if u == "" || seen[u] {
				continue
			}
			seen[u] = true
			out = append(out, u)
		}
	}
	return out
}

// buildTrackers собирает финальный набор: live-список (best-srv ngosang) поверх
// вшитого fallback, дедуп. При провале фетча возвращает один fallback. Формат —
// один tier ([][]string), как ждёт AddTorrentSpec/AddTrackers.
func (c *Controller) buildTrackers() [][]string {
	var fetched []string
	if tiers, err := c.fetchTrackers(); err != nil {
		c.logger.Debug("tracker fetch failed, using fallback", "err", err)
	} else if len(tiers) > 0 {
		fetched = tiers[0]
	}

	merged := mergeDedupTrackers(fetched, fallbackTrackers)
	if len(merged) == 0 {
		return nil
	}
	return [][]string{merged}
}

// trackersSnapshot — потокобезопасное чтение текущего набора доп-трекеров.
// Набор всегда ЗАМЕНЯЕТСЯ целиком (никогда не мутируется на месте), поэтому
// читатель, держащий ссылку на старый слайс, в безопасности.
func (c *Controller) trackersSnapshot() [][]string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.trackers
}

// setTrackers — потокобезопасная замена набора доп-трекеров.
func (c *Controller) setTrackers(t [][]string) {
	c.mu.Lock()
	c.trackers = t
	c.mu.Unlock()
}

// startTrackerRefresh — фоновая горутина: периодически перечитывает live-список
// и дотягивает его к уже запущенным торрентам (AddTrackers идемпотентен —
// существующие URL пропускаются). Останавливается на Shutdown (shutdownCtx).
func (c *Controller) startTrackerRefresh() {
	ticker := time.NewTicker(trackerRefreshInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			c.refreshTrackers()
		case <-c.shutdownCtx.Done():
			return
		}
	}
}

// refreshTrackers перечитывает набор и применяет его к живым торрентам.
func (c *Controller) refreshTrackers() {
	list := c.buildTrackers()
	if len(list) == 0 || len(list[0]) == 0 {
		return
	}
	c.setTrackers(list)

	c.mu.RLock()
	client := c.client
	c.mu.RUnlock()
	if client == nil {
		return
	}

	// AddTrackers вне локов: для каждого торрента добавляем свежие трекеры.
	// Новые URL подхватываются announce-логикой, существующие игнорируются.
	for _, to := range client.Torrents() {
		to.AddTrackers(list)
	}
	c.logger.Debug("refreshed announce trackers", "count", len(list[0]))
}
