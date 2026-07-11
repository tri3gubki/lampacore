// SPDX-FileCopyrightText: 2026 TorrPlay
// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package controller

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/anacrolix/generics"
	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
	"github.com/tri3gubki/palinkacore/internal/api"
	"github.com/tri3gubki/palinkacore/internal/database"
	"github.com/tri3gubki/palinkacore/internal/downloader"
	"github.com/tri3gubki/palinkacore/internal/utils"
	memstorage "github.com/tri3gubki/palinkacore/pkg/storage"
)

func (c *Controller) AddTorrent(w http.ResponseWriter, r *http.Request) {
	var req api.TorrentAdd

	defer r.Body.Close()

	contentType := r.Header.Get("Content-Type")

	switch {
	case strings.HasPrefix(contentType, "application/json"):
		// Handle JSON request (magnet or info hash).
		r.Body = http.MaxBytesReader(w, r.Body, maxJSONBodyBytes)
		err := json.NewDecoder(r.Body).Decode(&req)
		if err != nil {
			api.HTTPError(w, fmt.Sprintf("failed to decode JSON request: %v", err), http.StatusBadRequest)
			return
		}

		// Validate that we have either magnet or info hash.
		if req.Magnet == nil && req.Hash == nil {
			api.HTTPError(w, "either magnet or hash must be provided", http.StatusBadRequest)
			return
		}

	case strings.HasPrefix(contentType, "multipart/form-data"):
		err := r.ParseMultipartForm(multipartFormMaxMemory)
		if err != nil {
			api.HTTPError(w, fmt.Sprintf("failed to parse multipart form: %v", err), http.StatusBadRequest)
			return
		}

		file, header, err := r.FormFile("file")
		if err != nil {
			api.HTTPError(w, fmt.Sprintf("failed to get file: %v", err), http.StatusBadRequest)
			return
		}
		defer file.Close()

		if !strings.HasSuffix(strings.ToLower(header.Filename), ".torrent") {
			api.HTTPError(w, "file must be a .torrent file", http.StatusBadRequest)
			return
		}

		meta, err := metainfo.Load(file)
		if err != nil {
			api.HTTPError(w, fmt.Sprintf("invalid torrent file: %v", err), http.StatusBadRequest)
			return
		}

		magnetV2, err := meta.MagnetV2()
		if err != nil {
			api.HTTPError(w, fmt.Sprintf("failed to create magnet link: %v", err), http.StatusInternalServerError)
			return
		}

		category := r.FormValue("category")
		title := r.FormValue("title")
		poster := r.FormValue("poster")
		storage := r.FormValue("storage")

		// If no title provided, try to get it from the torrent.
		if title == "" {
			info, err := meta.UnmarshalInfo()
			if err == nil && info.Name != "" {
				title = info.Name
			}
		}

		if storage == "" {
			storage = string(api.Memory)
		}

		req = api.TorrentAdd{
			Category: &category,
			Magnet:   utils.Ptr(magnetV2.String()),
			Poster:   &poster,
			Storage:  (*api.TorrentStorage)(utils.Ptr(storage)),
			Title:    &title,
		}

	case contentType == "application/octet-stream":
		contentDisposition := r.Header.Get("Content-Disposition")
		var filename string
		if contentDisposition != "" {
			// Parse filename from Content-Disposition header.
			// Format: attachment; filename="file.torrent"
			matches := contentDispositionFilenameRe.FindStringSubmatch(contentDisposition)
			if len(matches) > 1 {
				filename = matches[1]
			}
		}

		if filename != "" && !strings.HasSuffix(strings.ToLower(filename), ".torrent") {
			api.HTTPError(w, "filename must end with .torrent", http.StatusBadRequest)
			return
		}

		meta, err := metainfo.Load(r.Body)
		if err != nil {
			api.HTTPError(w, fmt.Sprintf("invalid torrent file: %v", err), http.StatusBadRequest)
			return
		}

		magnetV2, err := meta.MagnetV2()
		if err != nil {
			api.HTTPError(w, fmt.Sprintf("failed to create magnet link: %v", err), http.StatusInternalServerError)
			return
		}

		var title string
		info, err := meta.UnmarshalInfo()
		if err == nil && info.Name != "" {
			title = info.Name
		}

		// There is no poster for octet-stream.
		req = api.TorrentAdd{
			Magnet:  utils.Ptr(magnetV2.String()),
			Storage: utils.Ptr(api.Memory),
			Title:   &title,
		}

	default:
		api.HTTPError(w,
			fmt.Sprintf("unsupported content type: %s. Use application/json, multipart/form-data, or application/octet-stream", contentType),
			http.StatusUnsupportedMediaType,
		)
		return
	}

	switch {
	case req.Hash != nil:
		req.Magnet = utils.Ptr(magnetURIfromHash(*req.Hash))
		fallthrough
	case req.Magnet != nil:
	default:
		api.HTTPError(w, "invalid hash or magnet link", http.StatusBadRequest)
		return
	}

	if utils.Val(req.Storage) == api.File && c.fileStoragePath() == "" {
		api.HTTPError(w, "file storage is not configured", http.StatusBadRequest)
		return
	}

	to, err := c.addTorrentByMagnet(*req.Magnet, utils.Val(req.Storage))
	if err != nil {
		api.HandleError(w, err)
		return
	}

	select {
	case <-to.GotInfo():
	case <-time.After(gotInfoTimeout):
		api.HTTPError(w, gotInfoTimeoutMsg, http.StatusGatewayTimeout)
		return
	}

	c.mu.Lock()
	resp, err := c.createTorrentInDBLocked(to, req)
	c.mu.Unlock()
	if err != nil {
		api.HandleError(w, err)
		return
	}

	to.Drop()
	<-to.Closed()
	c.logger.Debug("dropped torrent after adding to database", "hash", to.InfoHash())

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Location", fmt.Sprintf("/api/v1/torrents/%s", resp.Hash))
	w.WriteHeader(http.StatusCreated)
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		api.HTTPError(w, err.Error(), http.StatusInternalServerError)
	}
}

func (c *Controller) DeleteTorrent(w http.ResponseWriter, _ *http.Request, ih metainfo.Hash) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if err := c.deleteTorrentLocked(ih); err != nil {
		api.HandleError(w, err)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (c *Controller) GetTorrent(w http.ResponseWriter, r *http.Request, ih metainfo.Hash) {
	// RLock — ТОЛЬКО на быстрый DB-путь. Раньше defer держал его и на ветке
	// «нет в БД» через сетевое ожидание GotInfo до 30с: любой писатель
	// (пауза/удаление/настройки) вставал за ним, а из-за writer-preference
	// RWMutex за писателем застревали и все читатели → фризы всего API.
	c.mu.RLock()
	t, err := c.db.GetTorrent(ih)
	if err == nil {
		if t.Poster != nil {
			t.Poster = c.buildPosterUrl(r, *t.Poster)
		}
		c.mu.RUnlock()
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(t); err != nil {
			api.HTTPError(w, err.Error(), http.StatusInternalServerError)
		}
		return
	}
	c.mu.RUnlock()

	if !errors.Is(err, database.ErrTorrentNotFound) {
		api.HandleError(w, api.NewError(err.Error(), http.StatusInternalServerError))
		return
	}

	// If torrent is not in the database, fetch metadata from network — без
	// c.mu (addTorrentByHash самодостаточен: hls/stream зовут его так же).
	to, err := c.addTorrentByHash(ih)
	if err != nil {
		api.HandleError(w, err)
		return
	}

	select {
	case <-to.GotInfo():
		metadata := torrentToMetadata(to)
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(metadata); err != nil {
			api.HTTPError(w, err.Error(), http.StatusInternalServerError)
		}
	case <-time.After(gotInfoTimeout):
		api.HTTPError(w, gotInfoTimeoutMsg, http.StatusGatewayTimeout)
	}
}

func (c *Controller) GetTorrentStats(w http.ResponseWriter, _ *http.Request, ih metainfo.Hash) {
	to, err := c.addTorrentByHash(ih)
	if err != nil {
		api.HandleError(w, err)
		return
	}

	select {
	case <-to.GotInfo():
	case <-time.After(gotInfoTimeout):
		api.HTTPError(w, gotInfoTimeoutMsg, http.StatusGatewayTimeout)
		return
	}

	stats, err := c.buildTorrentStats(to)
	if err != nil {
		api.HandleError(w, err)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(stats); err != nil {
		api.HTTPError(w, err.Error(), http.StatusInternalServerError)
	}
}

func (c *Controller) ListTorrents(w http.ResponseWriter, r *http.Request, params api.ListTorrentsParams) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	var opts []torrentsOpt
	if params.Categories != nil {
		opts = append(opts, categoryOpt(*params.Categories...))
	}
	if params.Hashes != nil {
		opts = append(opts, hashOpt(*params.Hashes...))
	}
	if params.Names != nil {
		opts = append(opts, nameOpt(*params.Names...))
	}

	ts, err := c.listTorrentsRLocked(r, opts...)
	if err != nil {
		api.HandleError(w, err)
		return
	}

	total := len(ts)

	limit := 0
	if params.Limit != nil && *params.Limit >= 1 {
		limit = *params.Limit
	}
	offset := 0
	if params.Offset != nil && *params.Offset >= 1 {
		offset = *params.Offset
	}

	if offset > 0 {
		if offset < len(ts) {
			ts = ts[offset:]
		} else {
			ts = []*api.Torrent{}
		}
	}

	if limit > 0 {
		if limit < len(ts) {
			ts = ts[:limit]
		}
	}

	out := make([]api.Torrent, 0, len(ts))
	for _, t := range ts {
		out = append(out, *t)
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(api.ListTorrents{
		Limit:    limit,
		Offset:   offset,
		Torrents: out,
		Total:    total,
	}); err != nil {
		api.HTTPError(w, err.Error(), http.StatusInternalServerError)
	}
}

func (c *Controller) UpdateTorrent(w http.ResponseWriter, r *http.Request, ih metainfo.Hash) {
	var req api.TorrentUpdate

	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		api.HTTPError(w, fmt.Sprintf("failed to read request, %v", err), http.StatusBadRequest)
		return
	}

	var posterNeedsUpdate bool
	if req.Poster != nil && *req.Poster != "" {
		c.posterUpdatesWG.Add(1)
		go c.handlePosterUpdate(ih, *req.Poster)
		posterNeedsUpdate = true
	}

	// If there are no other fields to update, and it's not a poster removal action,
	// we can return early.
	if req.Category == nil && req.Storage == nil && req.Title == nil && posterNeedsUpdate {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	if err := c.updateTorrent(r, ih, req); err != nil {
		api.HandleError(w, err)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// fileStoragePath — race-чистое чтение пути хранилища (S11в: указатель
// c.settings подменяется UpdateSettings под c.mu.Lock, читать без RLock из
// хендлеров без локов — data race). НЕ звать под c.mu (re-entrant RLock).
func (c *Controller) fileStoragePath() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return strings.TrimSpace(utils.Val(c.settings.FileStoragePath))
}

// safeStorageSubpath строит путь удаления данных торрента СТРОГО внутри root.
// info.Name приходит из метаданных раздачи (недоверенный источник): пустое имя
// превращало RemoveAll(root/имя) в снос ВСЕГО хранилища, а имя с ".."/
// сепараторами — в выход за корень (AUDIT-2026-07-09 S10).
func safeStorageSubpath(root, name string) (string, bool) {
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." {
		return "", false
	}
	p := filepath.Join(root, name)
	rel, err := filepath.Rel(root, p)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return p, true
}

func (c *Controller) addTorrentByHash(ih metainfo.Hash) (*torrent.Torrent, error) {
	if ih.IsZero() {
		// Пустой хеш — клиентская ошибка, не 500. api.HandleError выше
		// смотрит на api.Error и выдаёт указанный status.
		return nil, api.NewError("invalid torrent hash", http.StatusBadRequest)
	}

	t, err := c.db.GetTorrent(ih)
	if err != nil {
		if !errors.Is(err, database.ErrTorrentNotFound) {
			return nil, err
		}
		return c.loadTorrent(magnetURIfromHash(ih), api.Memory)
	}

	return c.loadTorrent(t.Magnet, utils.Val(t.Storage))
}

func (c *Controller) addTorrentByMagnet(uri string, storageType api.TorrentStorage) (*torrent.Torrent, error) {
	magnetV2, err := metainfo.ParseMagnetV2Uri(uri)
	if err != nil || magnetV2.InfoHash.Value.IsZero() {
		return nil, api.NewError(fmt.Sprintf("invalid magnet URI: %v", err), http.StatusBadRequest)
	}

	return c.loadTorrent(uri, storageType)
}

func (c *Controller) buildTorrentStats(to *torrent.Torrent) (*api.TorrentStats, error) {
	if to == nil {
		return nil, errors.New("cannot build stats from a nil torrent")
	}

	t, err := c.db.GetTorrent(to.InfoHash())
	isFileStorage := err == nil && utils.Val(t.Storage) == api.File

	stats := to.Stats()
	resp := &api.TorrentStats{
		ActivePeers:                 stats.ActivePeers,
		BytesHashed:                 stats.BytesHashed.Int64(),
		BytesRead:                   stats.BytesRead.Int64(),
		BytesReadData:               stats.BytesReadData.Int64(),
		BytesReadUsefulData:         stats.BytesReadUsefulData.Int64(),
		BytesReadUsefulIntendedData: stats.BytesReadUsefulIntendedData.Int64(),
		BytesWritten:                stats.BytesWritten.Int64(),
		BytesWrittenData:            stats.BytesWrittenData.Int64(),
		ChunksRead:                  stats.ChunksRead.Int64(),
		ChunksReadUseful:            stats.ChunksReadUseful.Int64(),
		ChunksReadWasted:            stats.ChunksReadWasted.Int64(),
		ChunksWritten:               stats.ChunksWritten.Int64(),
		ConnectedSeeders:            stats.ConnectedSeeders,
		HalfOpenPeers:               stats.HalfOpenPeers,
		MetadataChunksRead:          stats.MetadataChunksRead.Int64(),
		PendingPeers:                stats.PendingPeers,
		PiecesComplete:              stats.PiecesComplete,
		PiecesDirtiedBad:            stats.PiecesDirtiedBad.Int64(),
		PiecesDirtiedGood:           stats.PiecesDirtiedGood.Int64(),
		TotalPeers:                  stats.TotalPeers,
	}

	if isFileStorage {
		resp.CompletedSize = to.BytesCompleted()
		resp.InMemory = 0
		resp.InMemorySize = 0
		resp.MemoryStats = api.MemoryStats(c.storageClient.GetMemoryStats())
		resp.MemoryUsagePercentage = 0

		// Cap piece slice allocation: crafted/огромный torrent с миллионами
		// piece раньше тут аллоцировал гигабайтные slice'ы. 100k piece × 4MB
		// = 400GB верхняя граница; реальные ситуации не должны упираться.
		// HandleError у вызывающего GetTorrentStats увидит api.Error и выдаст 413.
		numPieces := to.NumPieces()
		if numPieces > maxTorrentPieces {
			return nil, api.NewError(fmt.Sprintf("torrent has %d pieces, exceeds limit of %d", numPieces, maxTorrentPieces), http.StatusRequestEntityTooLarge)
		}
		pieces := make([]api.PieceInfo, numPieces)
		for i := 0; i < numPieces; i++ {
			p := to.Piece(i)
			pieces[i] = api.PieceInfo{
				Complete: p.State().Complete,
				InMemory: false,
				Index:    p.Info().Index(),
				Size:     p.Info().Length(),
			}
		}
		resp.Pieces = pieces
		resp.TotalPieces = numPieces
		resp.TotalSize = to.Length()
	} else {
		storageStats, err := c.storageClient.GetTorrentMemoryStats(to.InfoHash())
		if err != nil {
			storageStats = &memstorage.TorrentMemoryStats{}
		}

		var pieces []api.PieceInfo
		if storageStats.Pieces != nil {
			pieces = make([]api.PieceInfo, 0, len(storageStats.Pieces))
			for _, p := range storageStats.Pieces {
				pieces = append(pieces, api.PieceInfo(p))
			}
		}

		resp.Pieces = pieces
		resp.CompletedSize = storageStats.CompletedSize
		resp.InMemory = storageStats.InMemory
		resp.InMemorySize = storageStats.InMemorySize
		resp.MemoryStats = api.MemoryStats(storageStats.MemoryStats)
		resp.MemoryUsagePercentage = storageStats.MemoryUsagePercentage
		resp.TotalPieces = storageStats.TotalPieces
		resp.TotalSize = storageStats.TotalSize
	}

	return resp, nil
}

func (c *Controller) createTorrentInDBLocked(to *torrent.Torrent, req api.TorrentAdd) (*api.Torrent, error) {
	if existing, err := c.db.GetTorrent(to.InfoHash()); err == nil {
		// «Скачать» поверх уже смотрящегося (online-кэш): дубликат-add с
		// постоянной категорией ПОВЫШАЕТ запись до постоянной — иначе зритель
		// видит «Сохранено», а janitor удаляет раздачу через 48ч. Понижение в
		// online при существующей постоянной НЕ делаем никогда.
		if req.Category != nil && *req.Category != watchCategory &&
			utils.Val(existing.Category) == watchCategory {
			existing.Category = req.Category
			if uerr := c.db.UpdateTorrent(existing); uerr != nil {
				c.logger.Error("promote to permanent failed", "hash", existing.Hash.HexString(), "err", uerr)
			} else {
				c.logger.Info("duplicate add promoted watch cache to permanent",
					"hash", existing.Hash.HexString(), "category", *req.Category)
			}
		}
		return nil, api.NewError(database.ErrTorrentExists.Error(), http.StatusConflict)
	}

	t := torrentToMetadata(to)
	t.Magnet = *req.Magnet
	t.Storage = req.Storage

	if req.Category != nil {
		t.Category = req.Category
	}

	if req.Title != nil {
		t.Title = req.Title
	}

	if err := c.db.CreateTorrent(t); err != nil {
		if errors.Is(err, database.ErrTorrentExists) {
			return nil, api.NewError(err.Error(), http.StatusConflict)
		}
		return nil, api.NewError(err.Error(), http.StatusInternalServerError)
	}

	if req.Poster != nil && *req.Poster != "" {
		c.posterUpdatesWG.Add(1)
		go c.handlePosterUpdate(t.Hash, *req.Poster)
	}

	return t, nil
}

func (c *Controller) deleteTorrentLocked(ih metainfo.Hash) error {
	t, dbErr := c.db.GetTorrent(ih)
	isDbTorrent := dbErr == nil

	// Гигиена стрим-состояния: якорь playhead и rate-limit самолечения.
	downloader.DropPlayhead(ih)
	dropHealState(ih)

	to, isClientTorrent := c.client.Torrent(ih)

	if !isDbTorrent && !isClientTorrent {
		st := http.StatusInternalServerError
		if errors.Is(dbErr, database.ErrTorrentNotFound) {
			st = http.StatusNotFound
		}
		return api.NewError(dbErr.Error(), st)
	}

	if isClientTorrent {
		to.Drop()
		<-to.Closed()
	}

	if isDbTorrent {
		if utils.Val(t.Storage) == api.File {
			if runtime.GOOS != "windows" && c.settings.FileStoragePath != nil && *c.settings.FileStoragePath != "" {
				if torrentStoragePath, ok := safeStorageSubpath(*c.settings.FileStoragePath, t.Name); ok {
					if err := os.RemoveAll(torrentStoragePath); err != nil {
						c.logger.Error("failed to delete torrent file storage", "path", torrentStoragePath, "error", err)
					}
				} else {
					c.logger.Warn("skip file cleanup: unsafe torrent name", "name", t.Name)
				}
			}
			if c.pieceCompletion != nil {
				if err := c.pieceCompletion.Delete(ih); err != nil {
					c.logger.Error("failed to delete piece completion data", "hash", ih, "error", err)
				}
			}
		}

		if err := c.db.DeleteTorrent(t.Hash); err != nil {
			return api.NewError(fmt.Sprintf("failed to delete torrent with hash %s", ih), http.StatusInternalServerError)
		}
	}

	return nil
}

func (c *Controller) listTorrentsRLocked(r *http.Request, opts ...torrentsOpt) ([]*api.Torrent, error) {
	ts, err := c.db.GetTorrents()
	if err != nil {
		return nil, api.NewError(err.Error(), http.StatusInternalServerError)
	}

	tsMap := make(map[metainfo.Hash]*api.Torrent, len(ts))
	for _, t := range ts {
		tsMap[t.Hash] = t
	}

	for _, to := range c.client.Torrents() {
		if _, ok := tsMap[to.InfoHash()]; !ok {
			select {
			case <-to.GotInfo():
				ts = append([]*api.Torrent{torrentToMetadata(to)}, ts...)
			case <-time.After(100 * time.Millisecond):
				continue
			}
		}
	}

	for _, opt := range opts {
		ts = opt(ts)
	}

	for _, t := range ts {
		if t.Poster != nil {
			t.Poster = c.buildPosterUrl(r, *t.Poster)
		}
	}

	return ts, nil
}

// loadTorrent is the single entry point for adding a torrent to the client.
// It handles adding trackers and managing torrents' lifetime in the torrent client.
func (c *Controller) loadTorrent(uri string, storageType api.TorrentStorage) (*torrent.Torrent, error) {
	spec, err := torrent.TorrentSpecFromMagnetUri(uri)
	if err != nil {
		return nil, fmt.Errorf("failed to parse magnet URI: %w", err)
	}
	return c.loadTorrentSpec(spec, storageType)
}

// loadTorrentFromMeta adds a torrent from a fully-loaded .torrent (metainfo).
// Unlike loadTorrent (magnet), the spec carries the info dict, so to.GotInfo()
// fires IMMEDIATELY — no DHT/peer metadata round-trip (the ~30s wait). Used by
// the .torrent file-upload path (Fix B) and the server-side .torrent fetch
// (Fix C).
func (c *Controller) loadTorrentFromMeta(mi *metainfo.MetaInfo, storageType api.TorrentStorage) (*torrent.Torrent, error) {
	spec, err := torrent.TorrentSpecFromMetaInfoErr(mi)
	if err != nil {
		return nil, fmt.Errorf("failed to build spec from metainfo: %w", err)
	}
	return c.loadTorrentSpec(spec, storageType)
}

// loadTorrentSpec applies trackers + file storage to a spec and registers it
// with the client. Shared by loadTorrent (magnet) and loadTorrentFromMeta.
func (c *Controller) loadTorrentSpec(spec *torrent.TorrentSpec, storageType api.TorrentStorage) (*torrent.Torrent, error) {
	if trackers := c.trackersSnapshot(); len(trackers) > 0 {
		spec.Trackers = append(spec.Trackers, trackers...)
	}

	if fileStoragePath := c.fileStoragePath(); storageType == api.File && fileStoragePath != "" {
		if _, err := os.Stat(fileStoragePath); os.IsNotExist(err) {
			if err := os.MkdirAll(fileStoragePath, 0755); err != nil {
				c.logger.Warn("failed to create file storage directory, falling back to memory storage", "error", err)
			}
		}

		if _, err := os.Stat(fileStoragePath); err == nil {
			opts := storage.NewFileClientOpts{
				ClientBaseDir:   fileStoragePath,
				PieceCompletion: c.pieceCompletion,
				UsePartFiles:    generics.Option[bool]{Value: false, Ok: true},
				Logger:          c.logger,
			}
			spec.Storage = storage.NewFileOpts(opts)
		}
	}

	to, _, err := c.client.AddTorrentSpec(spec)
	if err != nil {
		return nil, fmt.Errorf("failed to add torrent spec to client: %w", err)
	}

	// Дефолтная реакция anacrolix на ошибку записи куска — НАВСЕГДА выключить
	// скачивание данных торрента (onWriteChunkErr → disallowDataDownload):
	// один ErrInsufficientMemory под пиковой нагрузкой превращался в «фильм
	// больше не запускается до рестарта». Реакция зависит от ХРАНИЛИЩА:
	//   memory — жёстко выселяем половину RAM-кеша и продолжаем качать;
	//   file   — это диск (ENOSPC/права): эвикт RAM тут не лечит НИЧЕГО, а
	//            AllowDataDownload запускал бесконечный цикл «ошибка записи →
	//            эвикт → retry» с лог-штормом (AUDIT-2026-07-09 S7) — ставим
	//            торрент на паузу, зритель видит остановку на «Загрузках».
	// anacrolix зовёт колбэк в горутине.
	to.SetOnWriteChunkError(func(err error) {
		if storageType == api.File {
			c.logger.Error("chunk write failed on file storage (диск полон/права?) — торрент на паузу",
				"hash", to.InfoHash().HexString(), "err", err)
			ih := to.InfoHash()
			c.mu.Lock()
			if t, derr := c.db.GetTorrent(ih); derr == nil {
				t.Paused = utils.Ptr(true)
				_ = c.db.UpdateTorrent(t)
			}
			c.mu.Unlock()
			downloader.PauseTorrent(to)
			return
		}

		c.logger.Error("chunk write failed, force-evicting half the cache",
			"hash", to.InfoHash().HexString(), "err", err)

		c.mu.RLock()
		sc := c.storageClient
		var target int64
		if c.settings.MaxMemory != nil {
			target = *c.settings.MaxMemory / 2
		}
		c.mu.RUnlock()

		if sc != nil {
			sc.ForceEvict(target)
		}
		to.AllowDataDownload()
	})

	c.torrentTracker.mu.Lock()
	c.torrentTracker.torrents[to.InfoHash()] = time.Now()
	c.torrentTracker.mu.Unlock()

	return to, nil
}

func (c *Controller) updateTorrent(_ *http.Request, ih metainfo.Hash, req api.TorrentUpdate) error {
	c.mu.Lock()
	c.posterOpMu.Lock()

	t, err := c.db.GetTorrent(ih)
	if err != nil {
		c.posterOpMu.Unlock()
		c.mu.Unlock()
		st := http.StatusInternalServerError
		if errors.Is(err, database.ErrTorrentNotFound) {
			st = http.StatusNotFound
		}
		return api.NewError(err.Error(), st)
	}

	var needsUpdate, needsDrop bool
	if utils.Differ(t.Category, req.Category) {
		needsUpdate = true
		t.Category = req.Category
	}

	if req.Files != nil {
		for _, fileUpdate := range *req.Files {
			for i := range t.Files {
				if t.Files[i].Path == fileUpdate.Path {
					if fileUpdate.Viewed {
						now := time.Now()
						if t.Files[i].ViewedAt == nil || t.Files[i].ViewedAt.Before(now.Add(-fileViewedUpdateThreshold)) {
							t.Files[i].ViewedAt = &now
							needsUpdate = true
						}
					} else if t.Files[i].ViewedAt != nil {
						t.Files[i].ViewedAt = nil
						needsUpdate = true
					}
					break
				}
			}
		}
	}

	if req.Poster != nil && *req.Poster == "" {
		if t.Poster != nil {
			needsUpdate = true
			t.Poster = nil
		}
	}

	oldStorage := t.Storage
	if utils.Differ(t.Storage, req.Storage) {
		if utils.Val(req.Storage) == api.File && (c.settings.FileStoragePath == nil || *c.settings.FileStoragePath == "") {
			c.posterOpMu.Unlock()
			c.mu.Unlock()
			return api.NewError("file storage is not configured", http.StatusBadRequest)
		}
		needsUpdate = true
		needsDrop = true
		t.Storage = req.Storage
	}

	if utils.Differ(t.Title, req.Title) {
		needsUpdate = true
		t.Title = req.Title
	}

	if !needsUpdate {
		c.posterOpMu.Unlock()
		c.mu.Unlock()
		return nil
	}

	t.UpdatedAt = utils.Ptr(time.Now())
	if err := c.db.UpdateTorrent(t); err != nil {
		c.posterOpMu.Unlock()
		c.mu.Unlock()
		return api.NewError(fmt.Sprintf("failed to update torrent with hash %s", ih.HexString()), http.StatusInternalServerError)
	}

	c.posterOpMu.Unlock()
	c.mu.Unlock()

	if needsDrop {
		if to, ok := c.client.Torrent(ih); ok {
			to.Drop()
			<-to.Closed()
		}
	}

	if utils.Val(oldStorage) == api.File && utils.Val(t.Storage) == api.Memory {
		if runtime.GOOS != "windows" && c.settings.FileStoragePath != nil && *c.settings.FileStoragePath != "" {
			if torrentStoragePath, ok := safeStorageSubpath(*c.settings.FileStoragePath, t.Name); ok {
				if err := os.RemoveAll(torrentStoragePath); err != nil {
					c.logger.Error("failed to delete torrent file storage", "path", torrentStoragePath, "error", err)
				}
			} else {
				c.logger.Warn("skip file cleanup: unsafe torrent name", "name", t.Name)
			}
		}
		if c.pieceCompletion != nil {
			if err := c.pieceCompletion.Delete(ih); err != nil {
				c.logger.Error("failed to delete piece completion data", "hash", ih, "error", err)
			}
		}
	}

	return nil
}

type torrentsOpt func([]*api.Torrent) []*api.Torrent

func categoryOpt(categories ...string) func([]*api.Torrent) []*api.Torrent {
	return func(ts []*api.Torrent) []*api.Torrent {
		opted := []*api.Torrent{}
		for _, t := range ts {
			if t.Category != nil {
				if slices.Contains(categories, *t.Category) {
					opted = append(opted, t)
				}
			}
		}

		return opted
	}
}

func hashOpt(ihs ...metainfo.Hash) func([]*api.Torrent) []*api.Torrent {
	return func(ts []*api.Torrent) []*api.Torrent {
		opted := []*api.Torrent{}
		for _, t := range ts {
			if slices.ContainsFunc(ihs, func(ih metainfo.Hash) bool {
				return bytes.EqualFold(ih.Bytes(), t.Hash.Bytes())
			}) {
				opted = append(opted, t)
			}
		}

		return opted
	}
}

// nameOpt returns a filter function that selects torrents matching any of the provided names.
// The filter performs case-insensitive matching against torrent names.
func nameOpt(names ...string) func([]*api.Torrent) []*api.Torrent {
	lowerNames := make([]string, 0, len(names))
	for _, n := range names {
		lowerNames = append(lowerNames, strings.ToLower(n))
	}

	return func(ts []*api.Torrent) []*api.Torrent {
		opted := make([]*api.Torrent, 0, len(ts))

		for _, t := range ts {
			if slices.Contains(lowerNames, strings.ToLower(t.Name)) {
				opted = append(opted, t)
			}
		}

		return opted
	}
}

func magnetURIfromHash(ih metainfo.Hash) string {
	return "magnet:?xt=urn:btih:" + ih.HexString()
}

func torrentToMetadata(to *torrent.Torrent) *api.Torrent {
	ih := to.InfoHash()
	name := to.Name()
	files := make([]api.TorrentFile, 0, len(to.Files()))
	for _, f := range to.Files() {
		files = append(files, api.TorrentFile{
			Length: f.Length(),
			Name:   path.Base(f.Path()),
			Path:   f.Path(),
		})
	}

	meta := to.Metainfo()
	magnetV2, err := meta.MagnetV2()
	if err != nil {
		magnetV2 = metainfo.MagnetV2{
			InfoHash:    generics.Some(meta.HashInfoBytes()),
			DisplayName: name,
		}
	}

	magnet := magnetV2.String()
	if unescaped, err := url.QueryUnescape(magnet); err == nil {
		magnet = unescaped
	}

	return &api.Torrent{
		Files:      files,
		Hash:       ih,
		Name:       name,
		Magnet:     magnet,
		PieceCount: to.NumPieces(),
		Storage:    utils.Ptr(api.Memory),
		Title:      &name,
		TotalSize:  to.Length(),
	}
}
