// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

// qBittorrent WebUI-compatible control endpoints, used by Palinka's "Downloads"
// page (downloads.js). These bridge the qBit /api/v2 surface to PalinkaCore's
// engine + background downloader, so torrents added to disk (storage=file) can
// be listed, progress-tracked, paused, file-prioritized and deleted.
//
// These are registered as plain chi routes (see registerQBittorrentRoutes),
// not via the OpenAPI generator: qBit uses form-encoded requests and bespoke
// JSON/text responses that don't fit the spec-validated path. The original
// JSON-spec'd /api/v2/torrents/add stays in qbittorrent.go.
package controller

import (
	"encoding/json"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/types"
	"github.com/go-chi/chi/v5"
	"github.com/tri3gubki/palinkacore/internal/api"
	"github.com/tri3gubki/palinkacore/internal/downloader"
	"github.com/tri3gubki/palinkacore/internal/utils"
)

// qbitVersion is the qBittorrent version we advertise. Some clients gate
// behaviour on it; 5.x matches the ExtendedHandshakeClientVersion we send.
const qbitVersion = "5.1.4"

// downloadsVirtualRoot is the synthetic save-path prefix reported in
// content_path. Palinka's downloads.js strips it and matches the remainder
// against /files listings (which are rooted at FileStoragePath). Decoupling
// the reported prefix from the real on-disk path keeps both sides in sync
// regardless of where FileStoragePath actually points.
const downloadsVirtualRoot = "/downloads"

func (c *Controller) registerQBittorrentRoutes(r chi.Router) {
	r.Get("/api/v2/app/version", c.qbitAppVersion)
	r.Get("/api/v2/torrents/info", c.qbitTorrentsInfo)
	r.Get("/api/v2/torrents/files", c.qbitTorrentsFiles)
	r.Post("/api/v2/torrents/start", c.qbitTorrentsStart)
	r.Post("/api/v2/torrents/stop", c.qbitTorrentsStop)
	// qBit <5 names; Palinka uses start/stop but accept these for compatibility.
	r.Post("/api/v2/torrents/resume", c.qbitTorrentsStart)
	r.Post("/api/v2/torrents/pause", c.qbitTorrentsStop)
	r.Post("/api/v2/torrents/filePrio", c.qbitTorrentsFilePrio)
	r.Post("/api/v2/torrents/delete", c.qbitTorrentsDelete)
	// Не qBit-стандарт: удалить ОДНУ серию (файл) из многофайлового торрента
	// консистентно (priority 0 + удаление данных + сброс готовности кусков).
	r.Post("/api/v2/torrents/deleteFile", c.qbitTorrentsDeleteFile)
	// Не qBit-стандарт: «зритель включил файл N» — делает его головой
	// последовательной загрузки (см. ActiveFileIndex). Фронт зовёт перед
	// воспроизведением с диска (/files бэк не дёргает, сам бы не возобновил).
	r.Post("/api/v2/torrents/active", c.qbitTorrentsActive)
}

// qbitTorrentsActive помечает файл активным (голова загрузки) + снимает паузу +
// переназначает приоритеты. Идемпотентно, fire-and-forget со стороны фронта.
func (c *Controller) qbitTorrentsActive(w http.ResponseWriter, r *http.Request) {
	ih, ok := parseInfoHash(r.FormValue("hash"))
	if !ok {
		api.HTTPError(w, "invalid hash", http.StatusBadRequest)
		return
	}
	id, err := strconv.Atoi(r.FormValue("id"))
	if err != nil {
		api.HTTPError(w, "invalid id", http.StatusBadRequest)
		return
	}

	c.mu.Lock()
	t, err := c.db.GetTorrent(ih)
	if err != nil {
		c.mu.Unlock()
		api.HTTPError(w, "torrent not found", http.StatusNotFound)
		return
	}
	if id < 0 || id >= len(t.Files) {
		c.mu.Unlock()
		api.HTTPError(w, "file index out of range", http.StatusBadRequest)
		return
	}
	t.ActiveFileIndex = utils.Ptr(id)
	if t.Files[id].Priority != nil && *t.Files[id].Priority == 0 {
		t.Files[id].Priority = utils.Ptr(1)
	}
	t.Paused = utils.Ptr(false)
	// Продлеваем кэш: ViewedAt = сейчас. /active зовётся перед ЛЮБЫМ запуском
	// (в т.ч. игра с диска /files), поэтому недосмотренный кэш не удалится
	// janitor'ом, пока его смотрят (раньше ViewedAt бампился только на /stream).
	now := time.Now()
	t.Files[id].ViewedAt = &now
	_ = c.db.UpdateTorrent(t)
	c.mu.Unlock()

	// Онлайн-кэш: /active зовётся перед КАЖДЫМ запуском (в т.ч. игра с диска
	// /files, которая НЕ проходит через /stream) — двигаем окно «эта серия +
	// следующая» здесь. Раньше окно сдвигал только стрим: включение УЖЕ
	// скачанной серии не запускало предзагрузку следующей (репорт Ван-Пис),
	// а нули прежнего окна в БД pickHead читал как «пауза юзера» — очередь
	// умирала совсем.
	if utils.Val(t.Category) == watchCategory {
		if to, ok := c.client.Torrent(ih); ok {
			to.AllowDataDownload()
		}
		c.applyWatchPriorities(ih, id) // окно + engine-приоритеты + Kick внутри
	} else if to, ok := c.client.Torrent(ih); ok && to.Info() != nil {
		to.AllowDataDownload()
		downloader.ApplyFilePriorities(to, t)
		if c.downloader != nil {
			c.downloader.Kick()
		}
	}
	w.WriteHeader(http.StatusOK)
}

func (c *Controller) qbitAppVersion(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain")
	_, _ = w.Write([]byte(qbitVersion))
}

// qbitTorrentInfo is the subset of qBittorrent's torrent-list object that
// downloads.js consumes.
type qbitTorrentInfo struct {
	Hash        string  `json:"hash"`
	Name        string  `json:"name"`
	ContentPath string  `json:"content_path"`
	Size        int64   `json:"size"`
	Progress    float64 `json:"progress"`
	State       string  `json:"state"`
	Dlspeed     int64   `json:"dlspeed"`
	Upspeed     int64   `json:"upspeed"`
	NumSeeds    int     `json:"num_seeds"`
	NumLeechs   int     `json:"num_leechs"`
	Category    string  `json:"category"`
	// ExpiresAt — unix-секунды авто-удаления (только кэш-просмотры, category
	// "online"): момент последнего просмотра + 2 дня. Фронт рисует «⏳ N дн.».
	// 0/отсутствует — постоянная загрузка («Скачать»), бейдж «Сохранено».
	ExpiresAt int64 `json:"expires_at,omitempty"`
}

func (c *Controller) qbitTorrentsInfo(w http.ResponseWriter, _ *http.Request) {
	torrents, err := c.db.GetTorrents()
	if err != nil {
		api.HTTPError(w, err.Error(), http.StatusInternalServerError)
		return
	}

	out := make([]qbitTorrentInfo, 0, len(torrents))
	for _, t := range torrents {
		// Only file-storage torrents are "downloads"; memory ones are streams.
		if utils.Val(t.Storage) != api.File {
			continue
		}

		info := qbitTorrentInfo{
			Hash:        t.Hash.HexString(),
			Name:        t.Name,
			ContentPath: path.Join(downloadsVirtualRoot, t.Name),
			Size:        t.TotalSize,
			Category:    utils.Val(t.Category),
		}

		paused := utils.Val(t.Paused)
		// Не подгружен в движок (рестарт) → не знаем активность, считаем «качается»
		// (старое поведение). Подгружен → реальная голова (см. ниже).
		active := true
		if to, ok := c.client.Torrent(t.Hash); ok && to.Info() != nil {
			length := to.Length()
			if length > 0 {
				info.Progress = float64(to.BytesCompleted()) / float64(length)
			}
			stats := to.Stats()
			info.NumSeeds = stats.ConnectedSeeders
			info.NumLeechs = stats.ActivePeers - stats.ConnectedSeeders
			if info.NumLeechs < 0 {
				info.NumLeechs = 0
			}
			active = downloader.CurrentFileIndex(to, t) >= 0
		} else {
			// Торрент ещё не подгружен в движок (рестарт) → прогресс с диска.
			info.Progress = c.progressFromDisk(t)
		}
		info.State = qbitState(paused, info.Progress, active)
		if utils.Val(t.Category) == watchCategory {
			info.ExpiresAt = watchLastSeen(t).Add(watchTTL).Unix()
		}
		out = append(out, info)
	}

	writeJSON(w, out)
}

// progressFromDisk считает прогресс по сохранённой готовности кусков (.torrent.db,
// piececompletion), когда живой торрент ещё НЕ подгружен в движок. После рестарта
// контейнера торренты подцепляются фоном (ждут метаданные от пиров до 30с), и до
// этого BytesCompleted=0 → страница Загрузок показывала 0% у уже скачанного. Тут
// прогресс берётся прямо с диска — корректный сразу, без проигрывания.
// Доля по числу кусков (последний кусок чуть меньше — для индикатора неважно).
func (c *Controller) progressFromDisk(t *api.Torrent) float64 {
	if c.pieceCompletion == nil || t.PieceCount <= 0 {
		return 0
	}
	// Один запрос на торрент (S8): Get-на-каждый-кусок давал тысячи SELECT/с
	// на SSE-снапшоте для паузнутых торрентов (они не грузятся в движок).
	done, err := c.pieceCompletion.CompletedPieces(t.Hash)
	if err != nil {
		return 0
	}
	completed := 0
	for i := 0; i < t.PieceCount; i++ {
		if done[i] {
			completed++
		}
	}
	return float64(completed) / float64(t.PieceCount)
}

// fileProgressFromDisk — пофайловый прогресс по готовности кусков с диска, когда
// живого торрента нет (после рестарта). Куски файла = [offset, offset+length) →
// диапазон индексов по PieceSize. Смещения файлов — кумулятивные длины из БД.
func (c *Controller) fileProgressFromDisk(t *api.Torrent) map[string]float64 {
	out := map[string]float64{}
	ps := utils.Val(t.PieceSize)
	if c.pieceCompletion == nil || ps <= 0 {
		return out
	}
	completedSet, err := c.pieceCompletion.CompletedPieces(t.Hash) // один SELECT (S8)
	if err != nil {
		return out
	}
	var offset int64
	for _, f := range t.Files {
		if f.Length <= 0 {
			offset += f.Length
			continue
		}
		first := int(offset / ps)
		last := int((offset + f.Length - 1) / ps)
		total, done := 0, 0
		for i := first; i <= last; i++ {
			total++
			if completedSet[i] {
				done++
			}
		}
		if total > 0 {
			out[f.Path] = float64(done) / float64(total)
		}
		offset += f.Length
	}
	return out
}

// qbitState maps our (paused, progress, active) into a qBittorrent state string
// that downloads.js recognises (see torrent_paused / torrent_downloading there).
// active = реально качается активный файл-голова. «downloading» показываем ТОЛЬКО
// когда active: иначе (пауза ИЛИ нечего качать — кэш докачал active+1 и встал)
// карточка не должна врать «качается», когда всё стоит → «pausedDL».
func qbitState(paused bool, progress float64, active bool) string {
	if progress >= 0.999 {
		if paused {
			return "pausedUP"
		}
		return "uploading"
	}
	if paused || !active {
		return "pausedDL"
	}
	return "downloading"
}

type qbitFileInfo struct {
	Index    int     `json:"index"`
	Name     string  `json:"name"`
	Size     int64   `json:"size"`
	Progress float64 `json:"progress"`
	Priority int     `json:"priority"`
	// Dlspeed — скорость загрузки ИМЕННО этого файла (Б/с). Ненулевая только у
	// файла-головы (тот, что реально качается): фронт показывает скорость на
	// одной серии, а не на всех (качается только активная).
	Dlspeed int64 `json:"dlspeed,omitempty"`
}

func (c *Controller) qbitTorrentsFiles(w http.ResponseWriter, r *http.Request) {
	ih, ok := parseInfoHash(r.URL.Query().Get("hash"))
	if !ok {
		api.HTTPError(w, "invalid hash", http.StatusBadRequest)
		return
	}

	t, err := c.db.GetTorrent(ih)
	if err != nil {
		api.HTTPError(w, "torrent not found", http.StatusNotFound)
		return
	}

	// Live per-file progress + скорость активного файла (как в SSE-снапшоте).
	liveProgress := map[string]float64{}
	activeIdx := -1
	var torrentSpeed int64
	if to, ok := c.client.Torrent(ih); ok && to.Info() != nil {
		for _, f := range to.Files() {
			if f.Length() > 0 {
				liveProgress[f.Path()] = float64(f.BytesCompleted()) / float64(f.Length())
			}
		}
		activeIdx = downloader.CurrentFileIndex(to, t)
		torrentSpeed = int64(sumPeerDownloadRate(to))
	} else {
		// Не подгружен в движок (рестарт) → пофайловый прогресс с диска.
		liveProgress = c.fileProgressFromDisk(t)
	}

	out := make([]qbitFileInfo, 0, len(t.Files))
	for i, f := range t.Files {
		prio := 1
		if f.Priority != nil {
			prio = *f.Priority
		}
		var fileSpeed int64
		if i == activeIdx {
			fileSpeed = torrentSpeed
		}
		out = append(out, qbitFileInfo{
			Index:    i,
			Name:     f.Path,
			Size:     f.Length,
			Progress: liveProgress[f.Path],
			Priority: prio,
			Dlspeed:  fileSpeed,
		})
	}

	writeJSON(w, out)
}

func (c *Controller) qbitTorrentsStart(w http.ResponseWriter, r *http.Request) {
	c.setTorrentsPaused(w, r, false)
}

func (c *Controller) qbitTorrentsStop(w http.ResponseWriter, r *http.Request) {
	c.setTorrentsPaused(w, r, true)
}

func (c *Controller) setTorrentsPaused(w http.ResponseWriter, r *http.Request, paused bool) {
	for _, ih := range c.parseHashesParam(r) {
		c.mu.Lock()
		t, err := c.db.GetTorrent(ih)
		if err != nil {
			c.mu.Unlock()
			continue
		}
		t.Paused = utils.Ptr(paused)
		_ = c.db.UpdateTorrent(t)
		c.mu.Unlock()

		// Apply immediately to the live torrent if loaded.
		if to, ok := c.client.Torrent(ih); ok && to.Info() != nil {
			applyTorrentPaused(to, t, paused)
		}
	}
	w.WriteHeader(http.StatusOK)
}

// applyTorrentPaused stops or (re)starts downloading on a live torrent,
// honouring per-file priorities when resuming. The resume path reuses the
// downloader's shared ApplyFilePriorities so the logic lives in one place.
func applyTorrentPaused(to *torrent.Torrent, t *api.Torrent, paused bool) {
	if paused {
		// Гасим файлы И КУСКИ — per-piece приоритеты (prioritizeSequential)
		// переживают file-None и иначе продолжают качать на паузе.
		downloader.PauseTorrent(to)
		return
	}
	downloader.ApplyFilePriorities(to, t)
}

func (c *Controller) qbitTorrentsFilePrio(w http.ResponseWriter, r *http.Request) {
	ih, ok := parseInfoHash(r.FormValue("hash"))
	if !ok {
		api.HTTPError(w, "invalid hash", http.StatusBadRequest)
		return
	}
	id, err := strconv.Atoi(r.FormValue("id"))
	if err != nil {
		api.HTTPError(w, "invalid id", http.StatusBadRequest)
		return
	}
	prio, err := strconv.Atoi(r.FormValue("priority"))
	if err != nil {
		api.HTTPError(w, "invalid priority", http.StatusBadRequest)
		return
	}

	c.mu.Lock()
	t, err := c.db.GetTorrent(ih)
	if err != nil {
		c.mu.Unlock()
		api.HTTPError(w, "torrent not found", http.StatusNotFound)
		return
	}
	if id < 0 || id >= len(t.Files) {
		c.mu.Unlock()
		api.HTTPError(w, "file index out of range", http.StatusBadRequest)
		return
	}
	t.Files[id].Priority = utils.Ptr(prio)
	if prio != 0 {
		// Возобновление файла = сделать его ГОЛОВОЙ загрузки (как воспроизведение,
		// но без плеера): иначе для кэш-сезона голова осталась бы на прежней
		// (паузнутой) активной серии и кнопка «возобновить» ничего бы не качала
		// (репорт владельца). Снимаем и общую паузу торрента, чтобы файл поехал.
		t.ActiveFileIndex = utils.Ptr(id)
		t.Paused = utils.Ptr(false)
	}
	_ = c.db.UpdateTorrent(t)
	c.mu.Unlock()

	if to, ok := c.client.Torrent(ih); ok && to.Info() != nil {
		if files := to.Files(); id < len(files) {
			if prio == 0 {
				// Пауза файла: гасим файл И ЕГО КУСКИ. Per-piece приоритеты
				// (prioritizeSequential для активной серии) переживают file-None,
				// иначе паузнутая серия продолжает качаться (репорт владельца).
				f := files[id]
				f.SetPriority(types.PiecePriorityNone)
				for p := f.BeginPieceIndex(); p < f.EndPieceIndex(); p++ {
					to.Piece(p).SetPriority(types.PiecePriorityNone)
				}
			} else {
				// Возобновление: данные могли быть отключены прошлой паузой/ошибкой.
				to.AllowDataDownload()
			}
		}
		// Переназначаем приоритеты под новое состояние пауз: голова уходит на
		// следующий не-паузнутый незавершённый файл (или снятый с паузы файл снова
		// становится качаться). ApplyFilePriorities читает t.Files[].Priority.
		downloader.ApplyFilePriorities(to, t)
		if prio != 0 && c.downloader != nil {
			c.downloader.Kick()
		}
	}

	w.WriteHeader(http.StatusOK)
}

// qbitTorrentsDeleteFile удаляет ОДНУ серию (файл) из многофайлового торрента
// ПРАВИЛЬНО. Мало стереть файл с диска: движок продолжал считать его куски
// готовыми (piece-completion в .torrent.db), поэтому серия «возвращалась» в
// списке с прежним процентом, а воспроизведение отдавало БИТЬЁ — читало куски,
// помеченные готовыми, но данных на диске уже нет (репорт владельца). Здесь
// делаем удаление консистентным: priority 0 (downloader не качает) + сброс
// приоритета кусков + удаление данных с диска + ПЕРЕПРОВЕРКА готовых кусков
// (VerifyData: данных нет → куски помечаются некомплитными → прогресс файла
// становится 0, призрак исчезает). Серия остаётся в торренте (её нельзя убрать
// из метаданных), но теперь честно 0% и переигрывается догоняющим стримом.
func (c *Controller) qbitTorrentsDeleteFile(w http.ResponseWriter, r *http.Request) {
	ih, ok := parseInfoHash(r.FormValue("hash"))
	if !ok {
		api.HTTPError(w, "invalid hash", http.StatusBadRequest)
		return
	}
	id, err := strconv.Atoi(r.FormValue("id"))
	if err != nil {
		api.HTTPError(w, "invalid id", http.StatusBadRequest)
		return
	}

	// 1. БД: priority 0 (downloader пропускает файл даже после ре-адда). Если
	//    удаляемая серия была активной — снимаем активность, иначе play/downloader
	//    её воскресит.
	c.mu.Lock()
	t, dberr := c.db.GetTorrent(ih)
	if dberr == nil {
		if id < 0 || id >= len(t.Files) {
			c.mu.Unlock()
			api.HTTPError(w, "file index out of range", http.StatusBadRequest)
			return
		}
		t.Files[id].Priority = utils.Ptr(0)
		if t.ActiveFileIndex != nil && *t.ActiveFileIndex == id {
			t.ActiveFileIndex = nil
		}
		_ = c.db.UpdateTorrent(t)
	}
	c.mu.Unlock()

	// 2. Движок: нужен загруженный торрент, чтобы добраться до кусков. Обычно он
	//    уже в движке (качается); если нет — поднимаем.
	to, inEngine := c.client.Torrent(ih)
	if !inEngine || to.Info() == nil {
		var aerr error
		to, aerr = c.addTorrentByMagnet(magnetURIfromHash(ih), c.watchStorageType())
		if aerr != nil {
			api.HandleError(w, aerr)
			return
		}
		select {
		case <-to.GotInfo():
		case <-time.After(gotInfoTimeout):
			api.HTTPError(w, gotInfoTimeoutMsg, http.StatusGatewayTimeout)
			return
		}
	}
	files := to.Files()
	if id < 0 || id >= len(files) {
		api.HTTPError(w, "file index out of range", http.StatusBadRequest)
		return
	}
	f := files[id]

	// Стоп докачки этой серии: файл и все его куски — None.
	f.SetPriority(types.PiecePriorityNone)
	for p := f.BeginPieceIndex(); p < f.EndPieceIndex(); p++ {
		to.Piece(p).SetPriority(types.PiecePriorityNone)
	}

	// 3. Удаляем данные серии с диска (file-storage). Symlink не трогаем
	//    (defense-in-depth, как в filesDelete).
	if c.settings.FileStoragePath != nil && *c.settings.FileStoragePath != "" {
		root := *c.settings.FileStoragePath
		disk := filepath.Join(root, filepath.FromSlash(f.Path()))
		if rel, rerr := filepath.Rel(root, disk); rerr == nil && !strings.HasPrefix(rel, "..") {
			if info, lerr := os.Lstat(disk); lerr == nil && info.Mode()&os.ModeSymlink == 0 {
				_ = os.Remove(disk)
			}
		}
	}

	// 4. Перепроверяем ГОТОВЫЕ куски файла: данных нет → VerifyData помечает их
	//    некомплитными (незавершённые уже некомплитны — их не трогаем, чтобы не
	//    хешировать лишнее). После этого прогресс серии = 0, призрак убит.
	for p := f.BeginPieceIndex(); p < f.EndPieceIndex(); p++ {
		if to.Piece(p).State().Complete {
			_ = to.Piece(p).VerifyData()
		}
	}

	w.WriteHeader(http.StatusOK)
}

func (c *Controller) qbitTorrentsDelete(w http.ResponseWriter, r *http.Request) {
	// deleteFiles is part of the qBit contract; deleteTorrentLocked always
	// removes file-storage data, which matches Palinka's deleteFiles=true call.
	for _, ih := range c.parseHashesParam(r) {
		c.mu.Lock()
		err := c.deleteTorrentLocked(ih)
		c.mu.Unlock()
		if err != nil {
			c.logger.Debug("qbit delete: " + err.Error())
		}
	}
	w.WriteHeader(http.StatusOK)
}

// parseHashesParam reads the qBit `hashes` param (form or query), pipe- or
// comma-separated, and returns valid info hashes.
func (c *Controller) parseHashesParam(r *http.Request) []metainfo.Hash {
	raw := r.FormValue("hashes")
	if raw == "" {
		raw = r.URL.Query().Get("hashes")
	}
	if raw == "" {
		return nil
	}
	fields := strings.FieldsFunc(raw, func(r rune) bool { return r == '|' || r == ',' })
	out := make([]metainfo.Hash, 0, len(fields))
	for _, f := range fields {
		if ih, ok := parseInfoHash(strings.TrimSpace(f)); ok {
			out = append(out, ih)
		}
	}
	return out
}

func parseInfoHash(s string) (metainfo.Hash, bool) {
	s = strings.TrimSpace(s)
	if len(s) != 40 {
		return metainfo.Hash{}, false
	}
	var h metainfo.Hash
	if err := h.FromHexString(s); err != nil {
		return metainfo.Hash{}, false
	}
	return h, true
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		api.HTTPError(w, err.Error(), http.StatusInternalServerError)
	}
}
