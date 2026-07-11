// SPDX-FileCopyrightText: 2026 TorrPlay
// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/tri3gubki/palinkacore/internal/api"
	"github.com/tri3gubki/palinkacore/internal/downloader"
	"github.com/tri3gubki/palinkacore/internal/utils"
)

func (c *Controller) TSCache(w http.ResponseWriter, r *http.Request) {
	var req api.TSCacheRequest

	defer r.Body.Close()
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		api.HTTPError(w, fmt.Sprintf("failed to read request, %v", err), http.StatusBadRequest)
		return
	}

	ih, err := utils.HashFromHexString(req.Hash)
	if err != nil {
		api.HTTPError(w, err.Error(), http.StatusBadRequest)
		return
	}

	info, err := c.storageClient.GetTorrentMemoryStats(ih)
	// TotalPieces — это metainfo (общее число), а Pieces — это только
	// затронутые в storage. Они могут расходиться: после add торрента
	// TotalPieces сразу заполнено metainfo'м, а Pieces пуст до первого
	// чтения. Без явной проверки len(Pieces) индексация Pieces[0]/
	// Pieces[len-1] ниже паниковала бы (chi recover пишет 500, но всё
	// равно баг логики).
	if err != nil || info.TotalPieces == 0 || len(info.Pieces) == 0 {
		// FILE-storage (основной путь просмотра после W6/W8): в memory-кэше
		// его нет — карта кусков берётся из живого торрента движка. Раньше
		// всегда 400 «torrent is not loaded» → инфо-панель плеера без карты
		// буфера (AUDIT-2026-07-09 S9).
		if resp, ok := c.tsCacheFromEngine(ih); ok {
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(resp); err != nil {
				api.HTTPError(w, err.Error(), http.StatusInternalServerError)
			}
			return
		}
		api.HTTPError(w, "torrent is not loaded", http.StatusBadRequest)
		return
	}
	resp := api.TSCacheResponse{
		Capacity:     info.TotalSize,
		Pieces:       make(map[string]api.TSPieceInfo, len(info.Pieces)),
		PiecesCount:  info.TotalPieces,
		PiecesLength: info.Pieces[0].Size,
	}

	for _, piece := range info.Pieces {
		// strconv.Itoa, не fmt.Sprint(rune(...)): rune-конверсия превращала
		// индекс в символ с этим кодом (\x01, \x02, ...), а не в число.
		resp.Pieces[strconv.Itoa(piece.Index)] = api.TSPieceInfo{
			Completed: piece.Complete,
			ID:        piece.Index,
			Length:    piece.Size,
		}
	}
	resp.Readers = []api.TSReaderInfo{
		{
			Reader: info.Pieces[0].Index,
			Start:  info.Pieces[0].Index,
			End:    info.Pieces[len(info.Pieces)-1].Index,
		},
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		api.HTTPError(w, err.Error(), http.StatusInternalServerError)
	}
}

// tsCacheFromEngine строит карту кусков file-storage торрента из живого
// движка (memory-статистика есть только у RAM-кэша).
func (c *Controller) tsCacheFromEngine(ih metainfo.Hash) (api.TSCacheResponse, bool) {
	to, ok := c.client.Torrent(ih)
	if !ok || to.Info() == nil || to.NumPieces() == 0 {
		return api.TSCacheResponse{}, false
	}
	n := to.NumPieces()
	pieceLen := to.Info().PieceLength
	resp := api.TSCacheResponse{
		Capacity:     to.Length(),
		Pieces:       make(map[string]api.TSPieceInfo, n),
		PiecesCount:  n,
		PiecesLength: pieceLen,
	}
	for i := 0; i < n; i++ {
		resp.Pieces[strconv.Itoa(i)] = api.TSPieceInfo{
			Completed: to.Piece(i).State().Complete,
			ID:        i,
			Length:    pieceLen,
		}
	}
	resp.Readers = []api.TSReaderInfo{{Reader: 0, Start: 0, End: n - 1}}
	return resp, true
}

func (_ *Controller) TSEcho(w http.ResponseWriter, _ *http.Request) {
	_, _ = w.Write([]byte("MatriX.PalinkaCore"))
}

func (c *Controller) TSPlay(w http.ResponseWriter, r *http.Request, ih metainfo.Hash, index int) {
	if index > 0 {
		index-- // Adjust for 0-based index
	} else {
		index = 0
	}

	c.streamFile(w, r, ih, index)
}

// preloadWindowBytes — адаптивное стартовое окно прогрева: 2% файла в рамках
// [96МБ … 300МБ]. Лёгкий веб-рип стартует быстро, тяжёлый ремукс получает
// запас ~пары минут видео (просмотр-через-диск: дальше качается фоном).
func preloadWindowBytes(fileLen int64) int64 {
	w := fileLen / 50
	if w < preloadBufferBytes {
		w = preloadBufferBytes
	}
	if w > preloadBufferMax {
		w = preloadBufferMax
	}
	return w
}

const (
	// preloadBufferBytes — минимум стартового окна прогрева. Фронт
	// (torrent.js preload-гейт) ждёт готовности окна (preload_size из &stat)
	// и лишь тогда запускает внешний плеер.
	preloadBufferMax   = 300 << 20
	preloadBufferBytes = 96 << 20
	// preloadTailBytes — хвост файла (~8МБ): у MKV там лежат Cues, у MP4
	// может лежать moov. Плеер (ViMu) читает индекс СРАЗУ при открытии;
	// если хвоста нет в кеше — чтение висит на закачке, плеер отваливается
	// по таймауту и закрывается. Со второй попытки работало лишь потому,
	// что первая успевала прогреть хвост.
	preloadTailBytes = 8 << 20
)

// preloadTargetFile выбирает файл, к которому относится прогрев: явный index
// (1-based, как в TSPlay/TorrServer), иначе крупнейший файл раздачи — у
// однофайловых раздач это и есть видео. Раньше preload/stat игнорировали
// index и считали preload_offset смещением ОТ НАЧАЛА ТОРРЕНТА: для сезонных
// раздач грелась и мерилась область чужой серии, гейт пропускал плеер до
// готовности данных — «первый запуск открывает плеер и сразу закрывает».
func preloadTargetFile(to *torrent.Torrent, index *int) *torrent.File {
	files := to.Files()
	if len(files) == 0 {
		return nil
	}
	if index != nil {
		i := *index
		if i > 0 {
			i-- // 1-based → 0-based
		} else {
			i = 0
		}
		if i < len(files) {
			return files[i]
		}
	}
	largest := files[0]
	for _, f := range files[1:] {
		if f.Length() > largest.Length() {
			largest = f
		}
	}
	return largest
}

// pieceRangeForBytes переводит байтовый диапазон [begin, end) (в координатах
// торрента) в диапазон кусков [start, end).
func pieceRangeForBytes(pieceLength int64, numPieces int, begin, end int64) (int, int) {
	if pieceLength <= 0 || numPieces <= 0 || end <= begin {
		return 0, 0
	}
	s := int(begin / pieceLength)
	e := int((end + pieceLength - 1) / pieceLength)
	if s > numPieces {
		s = numPieces
	}
	if e > numPieces {
		e = numPieces
	}
	return s, e
}

// preloadFileWindows возвращает диапазоны кусков для прогрева файла:
// стартовое окно (~96МБ от offset ВНУТРИ файла) и непересекающийся с ним
// хвост файла (~8МБ — контейнерный индекс, см. preloadTailBytes).
// Используется и ?preload (качает их), и ?stat (отдаёт их готовность), чтобы
// гейт фронта мерил ИМЕННО нужную область, а не глобальный CompletedSize.
func preloadFileWindows(info *metainfo.Info, fileOff, fileLen, offset int64) (start, tail [2]int) {
	if offset < 0 {
		offset = 0
	}
	if offset > fileLen {
		offset = fileLen
	}
	numPieces := info.NumPieces()

	startBegin := fileOff + offset
	startEnd := startBegin + preloadWindowBytes(fileLen)
	if startEnd > fileOff+fileLen {
		startEnd = fileOff + fileLen
	}
	start[0], start[1] = pieceRangeForBytes(info.PieceLength, numPieces, startBegin, startEnd)

	tailBegin := fileOff + fileLen - preloadTailBytes
	if tailBegin < startEnd {
		tailBegin = startEnd // не пересекаемся со стартовым окном
	}
	tail[0], tail[1] = pieceRangeForBytes(info.PieceLength, numPieces, tailBegin, fileOff+fileLen)
	if tail[0] < start[1] {
		tail[0] = start[1]
	}
	// Пустой хвост (перемотка у самого конца файла: pieceRangeForBytes отдал
	// (0,0), а сдвиг tail[0] выше сделал диапазон перевёрнутым) — нормализуем
	// в чистый пустой [n,n), чтобы вызывающие не видели [big, 0).
	if tail[1] < tail[0] {
		tail[1] = tail[0]
	}
	return start, tail
}

func (c *Controller) TSStream(w http.ResponseWriter, r *http.Request, params api.TSStreamParams) {
	var (
		ih        metainfo.Hash
		magnetStr string
	)

	if strings.HasPrefix(params.Link, "magnet") {
		magnetStr = params.Link
	} else {
		var err error
		ih, err = utils.HashFromHexString(params.Link)
		if err != nil {
			api.HTTPError(w, err.Error(), http.StatusBadRequest)
			return
		}
		magnetStr = magnetURIfromHash(ih)
	}

	to, err := c.addTorrentByMagnet(magnetStr, c.watchStorageType())
	if err != nil {
		api.HandleError(w, err)
		return
	}

	if utils.Val(params.Preload) {
		select {
		case <-to.GotInfo():
		case <-time.After(gotInfoTimeout):
			writeEmptyJSON(w)
			return
		}
		// Прелоад греет стартовое окно (~96МБ) + хвост файла (контейнерный
		// индекс) — см. preloadFileWindows. preload_offset (байт-офсет позиции
		// резюма от фронта, ВНУТРИ файла) → греем именно середину при резюме.
		// DownloadPieces качает и без ридера.
		off, _ := strconv.ParseInt(r.URL.Query().Get("preload_offset"), 10, 64)
		info := to.Info()
		if f := preloadTargetFile(to, params.Index); f != nil && info != nil && info.PieceLength > 0 {
			if c.watchStorageType() == api.File {
				// Создаёт строку в БД ТОЛЬКО если её нет (новый watch-стрим:
				// Category=online, janitor приберёт через 48ч). Существующая
				// qbit-загрузка остаётся в своей категории.
				c.ensureWatchTorrentDB(to)
				if c.isWatchTorrent(to.InfoHash()) {
					// Watch-стрим: место на диске (при нехватке чистим кеш) и
					// «одна серия вперёд» через пофайловые приоритеты.
					if err := c.ensureWatchDiskSpace(f.Length()-f.BytesCompleted(), to.InfoHash()); err != nil {
						api.HandleError(w, err)
						return
					}
					idx := 0
					if params.Index != nil && *params.Index > 0 {
						idx = *params.Index - 1
					}
					c.applyWatchPriorities(to.InfoHash(), idx)
				} else {
					// Догоняющий просмотр СВОЕЙ qbit-загрузки: НЕ трогаем её
					// пофайловые приоритеты (applyWatchPriorities гасил бы
					// остальные серии сезона), только снимаем паузу и включаем
					// данные — просмотр = сигнал «качай».
					c.resumeForStreaming(to.InfoHash(), to, f)
				}
			}
			// Самолечение: если скачивание данных когда-то было отключено
			// (ошибка записи и т.п.), новый запуск просмотра включает его.
			to.AllowDataDownload()
			// Якорь для фонового загрузчика: его окна должны совпасть с
			// окнами прогрева (при off=0 эквивалентно старому поведению).
			if fi := slices.Index(to.Files(), f); fi >= 0 && off > 0 {
				downloader.SetPlayhead(to.InfoHash(), fi, off)
			}
			start, tail := preloadFileWindows(info, f.Offset(), f.Length(), off)
			for _, rg := range [][2]int{start, tail} {
				if rg[1] > rg[0] {
					to.DownloadPieces(rg[0], rg[1])
				}
			}
			// DownloadPieces опускает приоритет окна до Normal — это РОВНО приоритет
			// остального тела файла, поэтому пикер тянет куски вперемешку по всему
			// файлу, а окно прогрева стоит с дырами → бар буфера замирает. Поднимаем
			// ОБА окна гейта (старт + хвост) до Now ПОСЛЕ DownloadPieces, ЗЕРКАЛЯ
			// downloader.prioritizeSequential. Это ФИКСИРОВАННЫЙ набор кусков (не
			// скользящий), поэтому Now-пул конечен и весь докачивается → gate
			// открывается. КЛЮЧ к багу «бар виснет на ~75%»: Now нельзя давать
			// СКОЛЬЗЯЩЕМУ фронт-окну (это делает downloader через Next), иначе оно
			// вечно пополняет Now кусками с меньшим индексом и хвост голодает до конца
			// файла; здесь же оба окна фиксированы — конкуренции-голодовки нет.
			for _, rg := range [][2]int{start, tail} {
				for p := rg[0]; p < rg[1]; p++ {
					if !to.Piece(p).State().Complete {
						to.Piece(p).SetPriority(torrent.PiecePriorityNow)
					}
				}
			}
		} else {
			to.DownloadPieces(0, 2)
		}
		// Прогрев — fire-and-forget, но отдаём валидный JSON: фронт шлёт ?preload
		// с dataType:'json' и иначе пишет в консоль «JSON parse failed» (готовность
		// он опрашивает отдельным ?stat, который и возвращает прогресс).
		writeEmptyJSON(w)
		return
	}

	if utils.Val(params.Play) {
		// params.Index is optional; a client may send ?play without ?index.
		// Dereferencing it directly would panic — default to 1 (TorrServer convention).
		index := 1
		if params.Index != nil {
			index = *params.Index
		}
		c.TSPlay(w, r, ih, index)
		return
	}

	if utils.Val(params.Stat) {
		select {
		case <-to.GotInfo():
		case <-time.After(gotInfoTimeout):
			api.HTTPError(w, gotInfoTimeoutMsg, http.StatusGatewayTimeout)
			return
		}
		t := torrentToMetadata(to)
		resp := c.buildTSTorrentResponse(t, to)
		// Готовность мерим по ТЕМ ЖЕ окнам, что греет ?preload (стартовое окно
		// файла + хвост), а не по глобальному CompletedSize: иначе гейт фронта
		// видел уже-скачанные куски других серий/прошлых сеансов и запускал
		// ViMu до готовности реальной позиции воспроизведения.
		if info := to.Info(); info != nil && info.PieceLength > 0 {
			if f := preloadTargetFile(to, params.Index); f != nil {
				off, _ := strconv.ParseInt(r.URL.Query().Get("preload_offset"), 10, 64)
				start, tail := preloadFileWindows(info, f.Offset(), f.Length(), off)

				var done, total int64
				for _, rg := range [][2]int{start, tail} {
					for p := rg[0]; p < rg[1]; p++ {
						pl := int64(info.Piece(p).Length())
						total += pl
						if to.Piece(p).State().Complete {
							done += pl
						}
					}
				}
				// preloaded_bytes = РЕАЛЬНО готовые байты окна (без потолка) →
				// бар буфера на фронте растёт плавно 0→100%. Гейт запуска
				// (pb>=preload_size) всё равно требует ВЕСЬ хвост: он часть окна,
				// поэтому плеер не стартует без контейнерного индекса. Раньше тут
				// был потолок tail-gate (32МБ), он замораживал бар на ~20%.
				resp.PreloadedBytes = done
				resp.PreloadSize = total
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(resp); err != nil {
			api.HTTPError(w, err.Error(), http.StatusInternalServerError)
		}
		return
	}

	api.HTTPError(w, "invalid query params", http.StatusBadRequest)
}

// writeEmptyJSON отдаёт «200 {}» — для запросов вроде ?preload, у которых нет
// полезного тела, но фронт парсит ответ как JSON.
func writeEmptyJSON(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte("{}"))
}

func (c *Controller) buildTSTorrentResponse(t *api.Torrent, to *torrent.Torrent) api.TSTorrentResponse {
	fileStats := make([]api.TSTorrentFileStat, 0, len(t.Files))
	for idx, f := range t.Files {
		fileStats = append(fileStats, api.TSTorrentFileStat{
			ID:       idx + 1,
			Length:   f.Length,
			Name:     f.Name,
			Path:     f.Path,
			ViewedAt: f.ViewedAt,
		})
	}

	resp := api.TSTorrentResponse{
		Category:  t.Category,
		FileStats: &fileStats,
		Hash:      t.Hash.HexString(),
		Name:      t.Name,
		Poster:    t.Poster,
		Title:     *t.Title,
		Timestamp: utils.Val(t.CreatedAt).Unix(),
	}

	if to != nil {
		stats, err := c.buildTorrentStats(to)
		if err != nil {
			stats = &api.TorrentStats{}
		}

		resp.ActivePeers = stats.ActivePeers
		resp.BytesHashed = stats.BytesHashed
		resp.BytesRead = stats.BytesRead
		resp.BytesReadData = stats.BytesReadData
		resp.BytesReadUsefulData = stats.BytesReadUsefulData
		resp.BytesReadUsefulIntendedData = stats.BytesReadUsefulIntendedData
		resp.BytesWritten = stats.BytesWritten
		resp.BytesWrittenData = stats.BytesWrittenData
		resp.ChunksRead = stats.ChunksRead
		resp.ChunksReadUseful = stats.ChunksReadUseful
		resp.ChunksReadWasted = stats.ChunksReadWasted
		resp.ChunksWritten = stats.ChunksWritten
		resp.ConnectedSeeders = stats.ConnectedSeeders
		resp.HalfOpenPeers = stats.HalfOpenPeers
		resp.MetadataChunksRead = stats.MetadataChunksRead
		resp.PendingPeers = stats.PendingPeers
		resp.PiecesComplete = stats.PiecesComplete
		resp.PiecesDirtiedBad = stats.PiecesDirtiedBad
		resp.PiecesDirtiedGood = stats.PiecesDirtiedGood
		resp.TotalPeers = stats.TotalPeers

		peers := to.PeerConns()
		var totalDownloadRate float64
		for _, peer := range peers {
			totalDownloadRate += peer.Stats().DownloadRate
		}
		resp.DownloadSpeed = totalDownloadRate
		resp.LoadedSize = stats.InMemorySize
		resp.PreloadSize = stats.CompletedSize
		resp.PreloadedBytes = stats.CompletedSize
		resp.TorrentSize = to.Length()
	}

	return resp
}

func (c *Controller) parseLink(ctx context.Context, link *string) (*string, int, error) {
	err := errors.New("invalid link")
	if link == nil || *link == "" {
		return nil, http.StatusBadRequest, err
	}
	var magnet string
	u, err := url.Parse(*link)
	if err != nil {
		return nil, http.StatusBadRequest, err
	}
	switch u.Scheme {
	case "magnet":
		magnet = *link
	case "":
		ih, err := utils.HashFromHexString(*link)
		if err != nil {
			return nil, http.StatusBadRequest, err
		}
		magnet = magnetURIfromHash(ih)
	case "http", "https":
		resp, err := c.httpClient.Get(ctx, *link)
		if err != nil {
			return nil, http.StatusInternalServerError, err
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			return nil, http.StatusInternalServerError, fmt.Errorf("unexpected status: %d", resp.StatusCode)
		}
		meta, err := metainfo.Load(resp.Body)
		if err != nil {
			return nil, http.StatusBadRequest, err
		}
		magnetV2, err := meta.MagnetV2()
		if err != nil {
			return nil, http.StatusInternalServerError, err
		}
		magnet = magnetV2.String()
	case "file":
		meta, err := metainfo.LoadFromFile(*link)
		if err != nil {
			return nil, http.StatusBadRequest, err
		}
		magnetV2, err := meta.MagnetV2()
		if err != nil {
			return nil, http.StatusInternalServerError, err
		}
		magnet = magnetV2.String()
	default:
		return nil, http.StatusBadRequest, err
	}

	_, err = metainfo.ParseMagnetV2Uri(magnet)
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}

	return &magnet, 0, nil
}

func tSCorrectionMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Paths that need header correction.
		correctionPaths := map[string]bool{
			"/cache":    true,
			"/torrents": true,
			"/settings": true,
			"/viewed":   true,
		}

		if correctionPaths[r.URL.Path] {
			val := r.Header.Get("Content-Type")
			if val != "application/json" {
				// Remove problematic header.
				r.Header.Del("Content-Type")
				// Add correct header.
				r.Header.Set("Content-Type", "application/json")
			}
		}

		// Correct query params and path.
		if strings.HasPrefix(r.URL.Path, "/stream") {
			if r.URL.Path != "/stream" {
				r.URL.Path = "/stream"
				// RawPath сохраняет исходное процентное кодирование (например
				// «%2B» из «HDR10+»). Если его не обнулить, chi маршрутизирует по
				// нему, а не по переписанному Path → имена файлов с «+» давали 404
				// при старте стрима. Path уже нормализован, RawPath больше не нужен.
				r.URL.RawPath = ""
			}
			q := r.URL.Query()
			for _, param := range []string{"play", "preload", "stat"} {
				if q.Get(param) == "" && q.Has(param) {
					q.Set(param, "true")
					r.URL.RawQuery = q.Encode()
				}
			}
		}

		next.ServeHTTP(w, r)
	})
}
