// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

// events.go — SSE-поток состояния для фронта: GET /events.
// Заменяет поллинг (страница «Загрузки» дёргала qBit-эмуляцию раз в 4с):
// одно соединение, снапшот раз в секунду, ничего не считается когда
// подписчиков нет (handler просто не выполняется). Формы данных зеркалят
// qBit-эмуляцию (qbitTorrentInfo/qbitFileInfo) — фронт мапит без адаптеров.
package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path"
	"time"

	"github.com/anacrolix/torrent"
	chi "github.com/go-chi/chi/v5"
	"github.com/tri3gubki/palinkacore/internal/api"
	"github.com/tri3gubki/palinkacore/internal/downloader"
	"github.com/tri3gubki/palinkacore/internal/utils"
)

// sumPeerDownloadRate — суммарная скорость по живым peer-соединениям
// (та же метрика, что отдаёт TS-эндпоинт в DownloadSpeed).
func sumPeerDownloadRate(to *torrent.Torrent) float64 {
	var total float64
	for _, peer := range to.PeerConns() {
		total += peer.Stats().DownloadRate
	}
	return total
}

const eventsInterval = time.Second

type eventDownload struct {
	qbitTorrentInfo
	Files []qbitFileInfo `json:"files"`
}

type eventStream struct {
	Hash          string  `json:"hash"`
	Name          string  `json:"name"`
	DownloadSpeed float64 `json:"download_speed"`
	Peers         int     `json:"peers"`
	Seeders       int     `json:"seeders"`
}

type eventSnapshot struct {
	Downloads []eventDownload `json:"downloads"`
	Streams   []eventStream   `json:"streams"`
}

func (c *Controller) registerEventRoutes(r chi.Router) {
	r.Get("/events", c.handleEvents)
}

func (c *Controller) handleEvents(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		api.HTTPError(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	// nginx (/lc-фасад) уважает этот заголовок и не буферизует ответ —
	// события доходят сразу, без правок palinka.conf.
	w.Header().Set("X-Accel-Buffering", "no")

	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})

	send := func() bool {
		data, err := json.Marshal(c.buildEventSnapshot())
		if err != nil {
			return false
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
			return false
		}
		fl.Flush()
		return true
	}

	if !send() {
		return
	}

	ticker := time.NewTicker(eventsInterval)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			if !send() {
				return
			}
		}
	}
}

// buildEventSnapshot собирает текущее состояние: загрузки (file-storage, с
// пофайловым прогрессом — как qbitTorrentsInfo+qbitTorrentsFiles за один
// проход) и активные стримы (memory-storage с живой скоростью/пирами).
func (c *Controller) buildEventSnapshot() eventSnapshot {
	snap := eventSnapshot{
		Downloads: []eventDownload{},
		Streams:   []eventStream{},
	}

	torrents, err := c.db.GetTorrents()
	if err != nil {
		return snap
	}

	for _, t := range torrents {
		to, live := c.client.Torrent(t.Hash)
		hasInfo := live && to.Info() != nil

		if utils.Val(t.Storage) == api.File {
			d := eventDownload{
				qbitTorrentInfo: qbitTorrentInfo{
					Hash:        t.Hash.HexString(),
					Name:        t.Name,
					ContentPath: path.Join(downloadsVirtualRoot, t.Name),
					Size:        t.TotalSize,
					Category:    utils.Val(t.Category),
				},
				Files: []qbitFileInfo{},
			}
			if utils.Val(t.Category) == watchCategory {
				d.ExpiresAt = watchLastSeen(t).Add(watchTTL).Unix()
			}

			liveProgress := map[string]float64{}
			if hasInfo {
				length := to.Length()
				if length > 0 {
					d.Progress = float64(to.BytesCompleted()) / float64(length)
				}
				stats := to.Stats()
				d.NumSeeds = stats.ConnectedSeeders
				d.NumLeechs = stats.ActivePeers - stats.ConnectedSeeders
				if d.NumLeechs < 0 {
					d.NumLeechs = 0
				}
				d.Dlspeed = int64(sumPeerDownloadRate(to))
				for _, f := range to.Files() {
					if f.Length() > 0 {
						liveProgress[f.Path()] = float64(f.BytesCompleted()) / float64(f.Length())
					}
				}
			} else {
				// Не подгружен в движок (рестарт) → прогресс с диска (.torrent.db).
				d.Progress = c.progressFromDisk(t)
			}

			// Активный файл-голова (реально качается). Нужен и для статуса
			// (downloading только при активной голове), и для скорости (только её).
			// Не подгружен (рестарт) → не знаем, считаем «качается» (старое поведение).
			activeIdx := -1
			active := true
			if hasInfo {
				activeIdx = downloader.CurrentFileIndex(to, t)
				active = activeIdx >= 0
			}
			d.State = qbitState(utils.Val(t.Paused), d.Progress, active)
			for i, f := range t.Files {
				prio := 1
				if f.Priority != nil {
					prio = *f.Priority
				}
				var fileSpeed int64
				if i == activeIdx {
					fileSpeed = d.Dlspeed
				}
				d.Files = append(d.Files, qbitFileInfo{
					Index:    i,
					Name:     f.Path,
					Size:     f.Length,
					Progress: liveProgress[f.Path],
					Priority: prio,
					Dlspeed:  fileSpeed,
				})
			}

			snap.Downloads = append(snap.Downloads, d)
			continue
		}

		if hasInfo {
			stats := to.Stats()
			snap.Streams = append(snap.Streams, eventStream{
				Hash:          t.Hash.HexString(),
				Name:          t.Name,
				DownloadSpeed: sumPeerDownloadRate(to),
				Peers:         stats.ActivePeers,
				Seeders:       stats.ConnectedSeeders,
			})
		}
	}

	return snap
}
