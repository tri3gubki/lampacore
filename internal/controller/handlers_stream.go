// SPDX-FileCopyrightText: 2026 TorrPlay
// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package controller

import (
	"fmt"
	"net/http"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/tri3gubki/palinkacore/internal/api"
	"github.com/tri3gubki/palinkacore/internal/downloader"
	"github.com/tri3gubki/palinkacore/internal/utils"
)

// resumeForStreaming — просмотр = сигнал «качай»: запуск/перемотка файла
// qbit-загрузки снимает паузу торрента и файла и включает скачивание данных.
// Без этого зритель, открывший серию на паузе или мотнувший в нескачанную
// область, зависал: reader ждал куски, которые никто не собирался качать.
func (c *Controller) resumeForStreaming(ih metainfo.Hash, to *torrent.Torrent, file *torrent.File) {
	c.mu.Lock()
	t, err := c.db.GetTorrent(ih)
	if err != nil || t.Storage == nil || *t.Storage != api.File {
		c.mu.Unlock()
		return
	}
	// Воспроизводимый файл становится ГОЛОВОЙ последовательной загрузки: его
	// (и следующий за ним после докачки) качаем, остальные серии гасим. Любой
	// старт/перемотка/переключение серии переставляет голову → прежняя серия
	// встаёт в очередь, новая качается. Снимаем паузу торрента и файла.
	idx := slices.Index(to.Files(), file)
	if idx >= 0 {
		t.ActiveFileIndex = utils.Ptr(idx)
		if idx < len(t.Files) && t.Files[idx].Priority != nil && *t.Files[idx].Priority == 0 {
			t.Files[idx].Priority = utils.Ptr(1)
		}
	}
	t.Paused = utils.Ptr(false)
	_ = c.db.UpdateTorrent(t)
	c.mu.Unlock()

	// Самолечение: данные могли быть отключены (пауза / прошлая ошибка записи).
	// Приоритеты переназначаем ВСЕГДА (не только при смене паузы) — иначе
	// переключение серии не переставило бы голову загрузки.
	to.AllowDataDownload()
	downloader.ApplyFilePriorities(to, t)
	if c.downloader != nil {
		c.downloader.Kick()
	}
}

func (c *Controller) GetPlaylist(w http.ResponseWriter, r *http.Request, params api.GetPlaylistParams) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	const suffix = ".m3u"
	audioExtensions := []string{
		".aac",
		".ac3",
		".aiff",
		".alac",
		".amr",
		".dff",
		".dsf",
		".dts",
		".flac",
		".it",
		".m3u",
		".m3u8",
		".m4a",
		".mid",
		".midi",
		".mod",
		".mp3",
		".oga",
		".ogg",
		".opus",
		".pcm",
		".ra",
		".wav",
		".wma",
		".wv",
		".xm",
	}
	videoExtensions := []string{
		".3gp",
		".asf",
		".avi",
		".flv",
		".m2ts",
		".m4v",
		".mkv",
		".mov",
		".mp4",
		".mpg",
		".mpeg",
		".mts",
		".mxf",
		".ogv",
		".rm",
		".ts",
		".vob",
		".webm",
		".wmv",
	}
	mediaExts := append(audioExtensions, videoExtensions...)

	var opts []torrentsOpt
	if params.Name != nil {
		name := strings.TrimSuffix(*params.Name, suffix)
		opts = append(opts, nameOpt(name))
	}

	ts, err := c.listTorrentsRLocked(r, opts...)
	if err != nil {
		api.HandleError(w, err)
		return
	}

	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	baseURL := fmt.Sprintf("%s://%s", scheme, r.Host)
	masterPlaylist := !(params.Name != nil && strings.HasSuffix(*params.Name, suffix))
	m3u := "#EXTM3U\n"

	for _, t := range ts {
		var hasMedia bool
		for _, f := range t.Files {
			ext := strings.ToLower(path.Ext(f.Name))
			if slices.Contains(mediaExts, ext) {
				if !masterPlaylist {
					m3u += fmt.Sprintf("#EXTINF:-1,%s\n", f.Path)
					m3u += fmt.Sprintf("%s/objects/%s\n", baseURL, f.Path)
				}
				hasMedia = true
				break
			}
		}
		if masterPlaylist && hasMedia {
			m3u += fmt.Sprintf("#EXTINF:-1,%s\n", t.Name)
			m3u += fmt.Sprintf("%s%s?name=%s%s\n", baseURL, r.URL.Path, t.Name, suffix)
		}
	}

	w.Header().Set("Content-Disposition", "attachment; filename=playlist.m3u")
	w.Header().Set("Content-Type", "application/x-mpegURL")
	_, _ = w.Write([]byte(m3u))
}

func (c *Controller) GetStream(w http.ResponseWriter, r *http.Request, ih metainfo.Hash, params api.GetStreamParams) {
	if params.Path != nil && params.Index != nil {
		api.HTTPError(w, "only one of 'path' or 'index' is allowed", http.StatusBadRequest)
		return
	}
	if params.Path != nil {
		c.streamFile(w, r, ih, *params.Path)
		return
	}
	if params.Index != nil {
		c.streamFile(w, r, ih, *params.Index)
		return
	}
	api.HTTPError(w, "one of 'path' or 'index' is required", http.StatusBadRequest)
}

func (c *Controller) HeadStream(w http.ResponseWriter, r *http.Request, ih metainfo.Hash, params api.HeadStreamParams) {
	if params.Path != nil && params.Index != nil {
		api.HTTPError(w, "only one of 'path' or 'index' is allowed", http.StatusBadRequest)
		return
	}
	if params.Path != nil {
		c.streamFile(w, r, ih, *params.Path)
		return
	}
	if params.Index != nil {
		c.streamFile(w, r, ih, *params.Index)
		return
	}
	api.HTTPError(w, "one of 'path' or 'index' is required", http.StatusBadRequest)
}

// streamFile is the internal implementation for streaming a torrent file.
// It can identify the file to stream by either a file path (string) or a file index (int).
func (c *Controller) streamFile(w http.ResponseWriter, r *http.Request, ih metainfo.Hash, fileIdentifier any) {
	to, err := c.addTorrentByHash(ih)
	if err != nil {
		api.HTTPError(w, err.Error(), http.StatusInternalServerError)
		return
	}

	select {
	case <-to.GotInfo():
	case <-time.After(gotInfoTimeout):
		api.HTTPError(w, gotInfoTimeoutMsg, http.StatusGatewayTimeout)
		return
	}

	var file *torrent.File

	switch v := fileIdentifier.(type) {
	case string: // File path
		idx := slices.IndexFunc(to.Files(), func(f *torrent.File) bool {
			return f.Path() == v
		})
		if idx < 0 {
			api.HTTPError(w, fmt.Sprintf("invalid file path %s", v), http.StatusBadRequest)
			return
		}
		file = to.Files()[idx]
	case int: // File index
		if v < 0 || v >= len(to.Files()) {
			api.HTTPError(w, "file index out of range", http.StatusBadRequest)
			return
		}
		file = to.Files()[v]
	default:
		api.HTTPError(w, "invalid file identifier", http.StatusInternalServerError)
		return
	}

	t, err := c.db.GetTorrent(ih)
	if err == nil {
		// Захватываем filePath ДО goroutine (не *torrent.File указатель,
		// чьё содержимое может меняться) и не пробрасываем *http.Request -
		// updateTorrent его не использует. Никаких stale-closures.
		filePath := file.Path()
		go func() {
			err := c.updateTorrent(nil, ih, api.TorrentUpdate{
				Files: &[]api.TorrentFileUpdate{
					{
						Path:   filePath,
						Viewed: true,
					},
				},
			})
			if err != nil {
				c.logger.Error("failed to update torrent", "err", err, "hash", ih)
			}
		}()
	}

	fileIdx := slices.Index(to.Files(), file)

	// PLAYHEAD до пересчёта приоритетов: старт Range-запроса — это будущая
	// позиция чтения; окно закачки якорится на неё сразу (resumeForStreaming/
	// applyWatchPriorities ниже пересчитают приоритеты уже с якорем).
	if start := rangeStartOffset(r.Header.Get("Range")); start >= 0 && fileIdx >= 0 {
		downloader.SetPlayhead(ih, fileIdx, start)
	}

	// Эфемерный онлайн-просмотр: окно «эта серия + следующая» сдвигается
	// на каждый старт стрима (включил следующую — докачается ещё одна).
	if c.isWatchTorrent(ih) {
		if fileIdx >= 0 {
			c.applyWatchPriorities(ih, fileIdx)
		}
	} else {
		c.resumeForStreaming(ih, to, file)
	}

	reader := file.NewReader()

	// Закрываем reader РОВНО один раз — по завершении отдачи (defer) И при разрыве
	// клиента (ctx.Done, ниже). Reap-on-disconnect критичен: ViMu открывает новое
	// соединение на каждый seek, а старый reader, заблокированный на Read() ещё не
	// скачанного куска, не замечал разрыва и висел в CLOSE-WAIT, продолжая держать
	// приоритет своего readahead-окна. Несколько таких зависших readers делили
	// полосу → активное чтение ViMu голодало. Close() разблокирует застрявший Read.
	var closeOnce sync.Once
	closeReader := func() { closeOnce.Do(func() { _ = reader.Close() }) }
	defer closeReader()

	isFileStorage := err == nil && utils.Val(t.Storage) == api.File

	if isFileStorage {
		reader.SetReadahead(fileStorageReadahead)
	} else {
		c.mu.RLock()
		readahead := int64(*c.settings.MaxMemory * int64(*c.settings.ReadaheadPercentage) / 100)
		c.mu.RUnlock()
		if readahead > maxStreamReadahead {
			readahead = maxStreamReadahead // фокус окна запросов (см. maxStreamReadahead)
		}
		if readahead < minStreamReadahead {
			readahead = minStreamReadahead // MaxMemory*%/100 мог дать ~0 → чтение без упреждения = рывки
		}
		reader.SetReadahead(readahead)
	}

	var once sync.Once
	releaseStream := c.incActiveStream(ih) // S5/S6: janitor/eviction не трогают торрент под живым ридером
	decrement := func() {
		once.Do(func() {
			c.metrics.DecStreamingTorrents()
			releaseStream()
		})
	}
	defer decrement()

	go func() {
		<-r.Context().Done()
		decrement()
		closeReader() // reap: разблокировать застрявший Read и освободить приоритеты readahead
	}()

	c.metrics.IncStreamingTorrents()

	// For streaming endpoints, it is important to disable the read and write timeouts.
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})
	_ = rc.SetWriteDeadline(time.Time{})

	// Обёртка ридера: playhead-репортинг (окно закачки едет за плеером),
	// сторож застрявшего Read (умершая раздача ≠ вечный молчащий сокет) и
	// самолечение битого кэша (ошибка чтения → VerifyData → перекачка).
	guard := newStreamGuard(reader, ih, fileIdx, file.Offset(), file.Length(),
		func() {
			if c.downloader != nil {
				c.downloader.Kick()
			}
		},
		func(fileReadPos int64) { c.healStreamRead(to, file.Offset(), file.Length(), fileReadPos) })
	go watchStreamStall(guard, r.Context().Done(), closeReader, c.logger, streamStallTimeout, stallCheckEvery)

	// Отдаём через НАШ reader (выше), которому применён большой стриминговый
	// readahead. Раньше тут был http.FileServerFS(gotorrentfs), открывавший СВОЙ
	// reader с дефолтным readahead gotorrentfs = 10МБ → SetReadahead выше был
	// no-op для реальной отдачи → упреждение всего 10МБ → reader постоянно догонял
	// дедлайн воспроизведения → anacrolix перезапрашивал куски-под-дедлайн у
	// нескольких пиров (~50% дублей-трафика) → эффективная скорость падала ниже
	// битрейта 4K → лаги. http.ServeContent сам обрабатывает Range/seek по ReadSeeker.
	http.ServeContent(w, r, file.Path(), time.Time{}, guard)
}
