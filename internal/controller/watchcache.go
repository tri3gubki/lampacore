// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

// watchcache.go — «просмотр через диск»: онлайн-просмотр качает торрент в
// file storage (как обычная загрузка), а не в RAM-кеш. Такие торренты
// помечаются Category=online («эфемерные») и живут максимум watchTTL:
// janitor удаляет их вместе с файлами; при нехватке места под новый просмотр
// кеш чистится досрочно (сначала — отдавшие ratio≥1, уважаем сообщество).
// Пользовательские загрузки (любая другая категория) НЕ трогаются никогда.
//
// ВЕСТИГИАЛЬНО после W6.3 (2026-06-12): фронт переведён на qbit-путь и больше НЕ
// создаёт эфемерные online-просмотры — «Смотреть» добавляет раздачу обычной
// загрузкой, поток идёт по resumeForStreaming (handlers_stream.go). Механика
// СОХРАНЕНА намеренно: (1) janitor дочищает СТАРЫЕ online-строки, оставшиеся в
// BBolt у существующих установок (удалить janitor — осиротить их навсегда);
// (2) memory-storage fallback (watchStorageType=Memory при ненастроенном диске)
// и прямой вызов /stream без предварительного add. Удалять только когда у всех
// установок не останется online-строк.
package controller

import (
	"fmt"
	"net/http"
	"os"
	"path"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/types"
	"github.com/tri3gubki/palinkacore/internal/api"
	"github.com/tri3gubki/palinkacore/internal/utils"
)

const (
	// watchCategory помечает эфемерные онлайн-просмотры в БД.
	watchCategory = "online"
	// watchTTL — сколько живёт онлайн-кеш с момента последнего просмотра.
	// Всё это время торрент остаётся в клиенте и СИДИРУЕТ.
	watchTTL = 48 * time.Hour
	// watchFreeReserve — минимальный запас места, который оставляем диску.
	watchFreeReserve = 5 << 30 // 5ГБ
)

// watchStorageType — хранилище для онлайн-просмотра. По умолчанию file
// (просмотр-через-диск); PALINKACORE_WATCH_STORAGE=memory — откат на RAM-кеш.
func (c *Controller) watchStorageType() api.TorrentStorage {
	if os.Getenv("PALINKACORE_WATCH_STORAGE") == "memory" {
		return api.Memory
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.settings.FileStoragePath == nil || *c.settings.FileStoragePath == "" {
		return api.Memory // диск не настроен — единственный вариант
	}
	return api.File
}

// ensureWatchTorrentDB создаёт БД-строку эфемерного просмотра, если её нет.
// Строка нужна загрузчику (пофайловые приоритеты) и janitor'у. Существующие
// строки (в т.ч. пользовательские загрузки того же торрента) не трогаем —
// у них своя категория и свой жизненный цикл.
func (c *Controller) ensureWatchTorrentDB(to *torrent.Torrent) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if _, err := c.db.GetTorrent(to.InfoHash()); err == nil {
		return
	}

	_, err := c.createTorrentInDBLocked(to, api.TorrentAdd{
		Category: utils.Ptr(watchCategory),
		Magnet:   utils.Ptr(magnetURIfromHash(to.InfoHash())),
		Storage:  utils.Ptr(api.File),
		Title:    utils.Ptr(to.Name()),
	})
	if err != nil {
		c.logger.Error("watch: failed to create db row", "hash", to.InfoHash().HexString(), "err", err)
	}
}

// watchVideoExts — видеорасширения (зеркало VIDEO_RE фронта): окно просмотра
// шагает по СЕРИЯМ, а в паках между видеофайлами лежат сабы/аудио.
var watchVideoExts = map[string]bool{
	".3gp": true, ".asf": true, ".avi": true, ".flv": true, ".m2ts": true,
	".m4v": true, ".mkv": true, ".mov": true, ".mp4": true, ".mpg": true,
	".mpeg": true, ".mts": true, ".ogv": true, ".ts": true, ".vob": true,
	".webm": true, ".wmv": true,
}

func isVideoPath(p string) bool {
	return watchVideoExts[strings.ToLower(path.Ext(p))]
}

// watchWindow — индексы окна «эта серия + следующая»: выбранный файл и
// следующий ВИДЕОФАЙЛ после него (в паках между сериями лежат .ass/.srt/.mka —
// «сырое +1» попадало в субтитры, и предзагрузка следующей серии умирала).
// next = -1, если следующего видео нет (последняя серия).
func watchWindow(files []api.TorrentFile, fileIdx int) (cur, next int) {
	next = -1
	for i := fileIdx + 1; i < len(files); i++ {
		if isVideoPath(files[i].Path) {
			next = i
			break
		}
	}
	return fileIdx, next
}

// applyWatchPriorities — правило «одна серия вперёд»: выбранный файл и
// следующий ВИДЕОФАЙЛ получают приоритет 1, остальные НЕзавершённые — 0.
// Последовательный загрузчик докачает выбранный, потом следующий, и встанет.
// Вызывается на КАЖДЫЙ запуск серии (стрим И игра с диска через /active) —
// включение следующей серии само сдвигает окно на одну вперёд.
func (c *Controller) applyWatchPriorities(ih metainfo.Hash, fileIdx int) {
	c.mu.Lock()
	t, err := c.db.GetTorrent(ih)
	if err != nil || utils.Val(t.Category) != watchCategory {
		c.mu.Unlock()
		return
	}
	cur, next := watchWindow(t.Files, fileIdx)
	for i := range t.Files {
		p := 0
		if i == cur || i == next {
			p = 1
		}
		t.Files[i].Priority = utils.Ptr(p)
	}
	_ = c.db.UpdateTorrent(t)
	c.mu.Unlock()

	if to, ok := c.client.Torrent(ih); ok && to.Info() != nil {
		for i, f := range to.Files() {
			if i == cur || i == next {
				f.SetPriority(types.PiecePriorityNormal)
			} else if f.BytesCompleted() < f.Length() {
				f.SetPriority(types.PiecePriorityNone)
			}
		}
	}

	c.downloader.Kick()
}

// freeDiskBytes — свободное место на разделе file storage.
func (c *Controller) freeDiskBytes() (uint64, error) {
	c.mu.RLock()
	path := utils.Val(c.settings.FileStoragePath)
	c.mu.RUnlock()
	if path == "" {
		return 0, fmt.Errorf("file storage is not configured")
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return uint64(st.Bavail) * uint64(st.Bsize), nil
}

// ensureWatchDiskSpace гарантирует место под need байт: при нехватке чистит
// онлайн-кеш (СНАЧАЛА отдавшие столько же, сколько скачали — ratio≥1, потом
// самые старые по последнему просмотру). Пользовательские загрузки не
// трогаются. Если места всё равно нет — ошибка 507 наружу.
func (c *Controller) ensureWatchDiskSpace(need int64, keep metainfo.Hash) error {
	required := uint64(need) + watchFreeReserve

	free, err := c.freeDiskBytes()
	if err != nil {
		return nil // не смогли измерить — не блокируем просмотр
	}
	if free >= required {
		return nil
	}

	type victim struct {
		hash     metainfo.Hash
		lastSeen time.Time
		ratioMet bool
	}
	var victims []victim

	ts, err := c.db.GetTorrents()
	if err != nil {
		return nil
	}
	now := time.Now()
	for _, t := range ts {
		if utils.Val(t.Category) != watchCategory || utils.Val(t.Storage) != api.File {
			continue
		}
		if t.Hash == keep {
			continue
		}
		v := victim{hash: t.Hash, lastSeen: watchLastSeen(t), ratioMet: true}
		if to, ok := c.client.Torrent(t.Hash); ok {
			stats := to.Stats()
			v.ratioMet = stats.BytesWrittenData.Int64() >= stats.BytesReadUsefulData.Int64()
		}
		// Только что смотрели (< 30 мин) — вероятно, играется сейчас, не трогаем.
		if now.Sub(v.lastSeen) < 30*time.Minute {
			continue
		}
		// Живой стрим-ридер (зритель на паузе >30 мин — ViewedAt не бампится):
		// вытеснение стирало данные из-под открытого ридера (S6).
		if c.hasActiveStream(t.Hash) {
			continue
		}
		victims = append(victims, v)
	}

	// ratio≥1 раньше; внутри группы — старее раньше.
	sort.Slice(victims, func(i, j int) bool {
		if victims[i].ratioMet != victims[j].ratioMet {
			return victims[i].ratioMet
		}
		return victims[i].lastSeen.Before(victims[j].lastSeen)
	})

	for _, v := range victims {
		c.mu.Lock()
		err := c.deleteTorrentLocked(v.hash)
		c.mu.Unlock()
		if err != nil {
			continue
		}
		c.logger.Info("watch cache evicted for space", "hash", v.hash.HexString(), "ratioMet", v.ratioMet)
		if free, err = c.freeDiskBytes(); err == nil && free >= required {
			return nil
		}
	}

	if free < required {
		return api.NewError(
			fmt.Sprintf("недостаточно места на диске: нужно ~%dГБ, свободно %dГБ (кеш онлайн-просмотров уже очищен)",
				required>>30, free>>30),
			http.StatusInsufficientStorage)
	}
	return nil
}

// watchLastSeen — момент последнего просмотра: свежайший ViewedAt, иначе создание.
func watchLastSeen(t *api.Torrent) time.Time {
	last := utils.Val(t.CreatedAt)
	for _, f := range t.Files {
		if f.ViewedAt != nil && f.ViewedAt.After(last) {
			last = *f.ViewedAt
		}
	}
	return last
}

// cleanupWatchCache — janitor: эфемерные просмотры старше watchTTL удаляются
// вместе с файлами. До этого момента торрент живёт в клиенте и сидирует.
func (c *Controller) cleanupWatchCache() {
	ts, err := c.db.GetTorrents()
	if err != nil {
		return
	}
	now := time.Now()
	for _, t := range ts {
		if utils.Val(t.Category) != watchCategory || utils.Val(t.Storage) != api.File {
			continue
		}
		if age := now.Sub(watchLastSeen(t)); age > watchTTL {
			c.mu.Lock()
			err := c.deleteTorrentLocked(t.Hash)
			c.mu.Unlock()
			if err == nil {
				c.logger.Info("watch cache expired", "hash", t.Hash.HexString(), "age", age)
			}
		}
	}
}

// isWatchTorrent — эфемерный ли это онлайн-просмотр (для janitor/приоритетов).
func (c *Controller) isWatchTorrent(ih metainfo.Hash) bool {
	t, err := c.db.GetTorrent(ih)
	return err == nil && utils.Val(t.Category) == watchCategory && utils.Val(t.Storage) == api.File
}
