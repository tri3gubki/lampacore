// SPDX-FileCopyrightText: 2026 TorrPlay
// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package downloader

import (
	"log/slog"
	"regexp"
	"sync"
	"time"

	"github.com/anacrolix/generics"
	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/storage"
	"github.com/anacrolix/torrent/types"
	"github.com/tri3gubki/palinkacore/internal/api"
	"github.com/tri3gubki/palinkacore/internal/database"
	"github.com/tri3gubki/palinkacore/internal/metrics"
)

// checkInterval — как часто перепроверяем торренты и переназначаем приоритеты
// кусков. 20s (а не минута) чтобы при последовательной загрузке быстро
// переключаться на следующий эпизод/двигать окно фронта. Для homelab с парой
// торрентов накладные расходы незаметны.
const checkInterval = 20 * time.Second

// sequentialWindow — сколько незавершённых кусков у фронта текущего файла
// держим в высоком приоритете. Большое окно (≈ сотни МБ) гарантирует, что
// загрузка не застопорится между тиками, оставаясь последовательной.
const sequentialWindow = 256

var gotInfoTimeout = 30 * time.Second

// Downloader is responsible for downloading torrents in the background.
type Downloader struct {
	client          *torrent.Client
	db              database.DatabaseInterface
	fileStoragePath string
	logger          *slog.Logger
	metrics         *metrics.Metrics
	mu              sync.Mutex
	pieceCompletion storage.PieceCompletion
	stop            chan struct{}
	kick            chan struct{}
	trackers        [][]string
}

// New creates a new Downloader.
func New(client *torrent.Client, db database.DatabaseInterface, logger *slog.Logger, m *metrics.Metrics, pc storage.PieceCompletion, fsp string, trackers [][]string) *Downloader {
	return &Downloader{
		client:          client,
		db:              db,
		fileStoragePath: fsp,
		logger:          logger,
		metrics:         m,
		pieceCompletion: pc,
		// Buffered (1): a Kick() while a cycle is running coalesces into one
		// pending wake-up instead of blocking the caller.
		kick:     make(chan struct{}, 1),
		trackers: trackers,
	}
}

// Kick asks the downloader to process torrents NOW instead of waiting for the
// next tick. Non-blocking; called right after a new torrent is persisted so a
// freshly-added download starts (and its file appears on disk) within ~1s rather
// than up to checkInterval (20s) later.
func (d *Downloader) Kick() {
	if d == nil || d.kick == nil {
		return
	}
	select {
	case d.kick <- struct{}{}:
	default: // a wake-up is already pending
	}
}

// Start starts the background downloader.
func (d *Downloader) Start() {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.stop != nil {
		d.logger.Info("background downloader already running")
		return
	}

	d.logger.Info("starting background downloader")
	d.stop = make(chan struct{})
	go d.run()
}

// Stop stops the background downloader.
func (d *Downloader) Stop() {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.stop == nil {
		d.logger.Info("background downloader not running")
		return
	}

	d.logger.Info("stopping background downloader")
	close(d.stop)
	d.stop = nil
}

func (d *Downloader) run() {
	ticker := time.NewTicker(checkInterval)
	defer ticker.Stop()

	d.logger.Info("background downloader started")

	// Run once on start
	d.processTorrents()

	for {
		select {
		case <-ticker.C:
			d.processTorrents()
		case <-d.kick:
			d.processTorrents()
		case <-d.stop:
			d.logger.Info("background downloader stopped")
			return
		}
	}
}

func (d *Downloader) processTorrents() {
	d.logger.Debug("checking for torrents to download in the background")

	torrents, err := d.db.GetTorrents()
	if err != nil {
		d.logger.Error("failed to get torrents from database", "error", err)
		return
	}

	var downloadingTorrents float64
	for _, t := range torrents {
		// Only process torrents with file storage.
		if t.Storage == nil || *t.Storage != api.File {
			continue
		}

		// Skip torrents the user paused via the qBit-compat control API.
		if t.Paused != nil && *t.Paused {
			if to, ok := d.client.Torrent(t.Hash); ok {
				PauseTorrent(to) // гасит файлы И куски (иначе per-piece приоритеты качают на паузе)
			}
			continue
		}

		to, ok := d.client.Torrent(t.Hash)
		if !ok {
			spec, err := torrent.TorrentSpecFromMagnetUri(t.Magnet)
			if err != nil {
				d.logger.Error("failed to create torrent spec from magnet", "hash", t.Hash, "error", err)
				continue
			}

			if len(d.trackers) > 0 {
				spec.Trackers = d.trackers
			}

			if d.fileStoragePath != "" && d.pieceCompletion != nil {
				opts := storage.NewFileClientOpts{
					ClientBaseDir:   d.fileStoragePath,
					PieceCompletion: d.pieceCompletion,
					UsePartFiles:    generics.Option[bool]{Value: false, Ok: true},
					Logger:          d.logger,
				}
				spec.Storage = storage.NewFileOpts(opts)
			} else {
				d.logger.Warn("file storage path or piece completion not configured, cannot background download", "hash", t.Hash)
				continue
			}

			to, _, err = d.client.AddTorrentSpec(spec)
			if err != nil {
				d.logger.Error("failed to add torrent to client for background download", "hash", t.Hash, "error", err)
				continue
			}
		}

		select {
		case <-to.GotInfo():
		case <-time.After(gotInfoTimeout):
			d.logger.Warn("timeout getting info for torrent", "hash", t.Hash)
			continue
		}

		if to.Length() == 0 {
			continue
		}

		// If torrent is complete, we don't need to do anything.
		if to.BytesCompleted() == to.Length() {
			d.logger.Debug("torrent is already complete", "hash", t.Hash)
			continue
		}

		downloadingTorrents++
		d.logger.Debug("starting background download for torrent", "hash", t.Hash)
		ApplyFilePriorities(to, t)
	}
	d.metrics.SetDownloadingTorrents(downloadingTorrents)
}

// PauseTorrent ПОЛНОСТЬЮ останавливает загрузку: гасит приоритеты И на уровне
// файлов, И на уровне КУСКОВ. Это критично: prioritizeSequential ставит
// per-piece приоритеты (Now/High/…), а file.SetPriority(None) их НЕ перекрывает
// (эффективный приоритет куска = max(файл, кусок)) — поэтому без сброса кусков
// «текущий» файл продолжает качаться на паузе.
func PauseTorrent(to *torrent.Torrent) {
	if to == nil || to.Info() == nil {
		return
	}
	for _, f := range to.Files() {
		f.SetPriority(types.PiecePriorityNone)
	}
	for i := 0; i < to.NumPieces(); i++ {
		to.Piece(i).SetPriority(types.PiecePriorityNone)
	}
}

// cacheCategory — кэш-просмотры («Смотреть»). Зеркало controller.watchCategory.
// Для них качаем минимум (активная серия + одна следующая), т.к. они временные.
const cacheCategory = "online"

// pickHead — чистый выбор файла-головы. skip(i) = «файл докачан ИЛИ на паузе
// юзера»; video(i) = «файл является серией» (видео по расширению).
//
//	oneAhead=false (постоянная загрузка «Скачать»): активный если не skip, иначе
//	  первый не-skip после него, иначе первый не-skip с начала → качаем ВСЁ
//	  (video не участвует).
//	oneAhead=true (кэш-просмотр): БЕЗ активной серии → -1 (только метаданные, ждём
//	  выбора серии). С активной: активный, иначе РОВНО следующая СЕРИЯ (первый
//	  ВИДЕОФАЙЛ после активного — между сериями лежат сабы/внешние дорожки,
//	  сырой a+1 на сабе с priority 0 давал head=-1 и гасил все приоритеты,
//	  включая следующую серию), иначе -1 → качаем active+1 серию и СТОП (сезон
//	  временный, не тянем весь). Зритель включит следующую — голова сдвинется.
//
// Вынесено для юнит-тестов (логика очередей серий без живого торрента).
func pickHead(n int, active *int, oneAhead bool, skip, video func(i int) bool) int {
	a := -1
	if active != nil && *active >= 0 && *active < n {
		a = *active
	}

	if oneAhead {
		// Кэш-просмотр БЕЗ выбранной серии (зритель только открыл список раздачи)
		// → -1: ничего не качаем, только метаданные. Закачка стартует ровно с той
		// серии, которую выберут (фронт зовёт /active → ActiveFileIndex). Иначе
		// открытие списка серий молча начинало тянуть первую серию.
		if a < 0 {
			return -1
		}
		if !skip(a) {
			return a
		}
		// «Одна следующая» решается ПЕРВЫМ видеофайлом после активного:
		// не skip → качаем его; skip (докачан/пауза) → стоп. Дальше не идём —
		// это уже вторая серия вперёд, кэшу столько не нужно.
		for i := a + 1; i < n; i++ {
			if !video(i) {
				continue
			}
			if !skip(i) {
				return i
			}
			return -1
		}
		return -1
	}

	head := 0
	if a >= 0 {
		head = a
	}
	for i := head; i < n; i++ {
		if !skip(i) {
			return i
		}
	}
	for i := 0; i < n; i++ {
		if !skip(i) {
			return i
		}
	}
	return -1
}

// videoExtRe — «файл является серией» (зеркало libraryVideoExtRe контроллера):
// oneAhead-очередь шагает по СЕРИЯМ, пропуская сабы/внешние дорожки между ними.
var videoExtRe = regexp.MustCompile(`(?i)\.(mkv|mp4|avi|mov|m4v|webm|ts|m2ts|mpeg|mpg|wmv|flv|vob|ogv)$`)

// headFileIndex — индекс файла-головы последовательной загрузки. Единый источник
// правды для приоритетов и отображения скорости. НЕ учитывает паузу торрента.
// Кэш-просмотр (online) с активным файлом → active + одна следующая, дальше стоп.
func headFileIndex(files []*torrent.File, t *api.Torrent) int {
	skip := func(i int) bool {
		userPaused := i < len(t.Files) && t.Files[i].Priority != nil && *t.Files[i].Priority == 0
		complete := files[i].Length() > 0 && files[i].BytesCompleted() >= files[i].Length()
		return userPaused || complete
	}
	video := func(i int) bool { return videoExtRe.MatchString(files[i].Path()) }
	oneAhead := t.Category != nil && *t.Category == cacheCategory
	return pickHead(len(files), t.ActiveFileIndex, oneAhead, skip, video)
}

// CurrentFileIndex возвращает индекс файла, который СЕЙЧАС качается, или -1
// (в т.ч. когда торрент на паузе). Используется для скорости только на активной
// серии. Та же голова, что в ApplyFilePriorities.
func CurrentFileIndex(to *torrent.Torrent, t *api.Torrent) int {
	if t.Paused != nil && *t.Paused {
		return -1
	}
	return headFileIndex(to.Files(), t)
}

// ApplyFilePriorities назначает приоритеты кусков для ПОСЛЕДОВАТЕЛЬНОЙ загрузки,
// уважая пользовательскую паузу файлов (filePrio=0 через qBit-API).
//
// Поведение:
//   - Файлы качаются ПО ОЧЕРЕДИ (важно для сериалов): активен только ОДИН файл —
//     тот, что зритель смотрит (ActiveFileIndex), а после его докачки следующий
//     за ним; остальные ждут (куски None). Без активного файла — первый
//     незавершённый с начала (фоновая закачка).
//   - Внутри текущего файла загрузка идёт ПОСЛЕДОВАТЕЛЬНО с начала: скользящее
//     окно у фронта получает высокий приоритет, плюс первый и последний кусок
//     (метаданные mkv/mp4 для мгновенной играбельности и перемотки). Хвост за
//     окном — Normal, чтобы докачивалось без стопора между тиками.
//
// Shared by the background downloader and the qBit start/resume handlers.
func ApplyFilePriorities(to *torrent.Torrent, t *api.Torrent) {
	files := to.Files()
	if len(files) == 0 {
		to.DownloadAll()
		return
	}

	complete := func(f *torrent.File) bool {
		return f.Length() > 0 && f.BytesCompleted() >= f.Length()
	}

	// Голова последовательной загрузки = активный (смотрят) файл, затем
	// следующий за ним; всё остальное гасим — качается ровно одна серия.
	currentIdx := headFileIndex(files, t)

	// Сначала гасим всё, кроме текущего (его выставим последним — так его
	// поштучные приоритеты выигрывают на кусках, общих с соседним файлом).
	for i, f := range files {
		if i == currentIdx || complete(f) {
			continue
		}
		// Пауза юзера ИЛИ файл в очереди за текущим — пока не качаем.
		// ВАЖНО: f.SetPriority(None) НЕ сбрасывает ПОКУСОЧНЫЕ приоритеты (эффективный
		// = max(файл, кусок) — см. PauseTorrent), поэтому при ПЕРЕКЛЮЧЕНИИ серии гейтовые
		// Now/Next, проставленные этому файлу, когда он был активным, ОСТАЮТСЯ и крадут
		// трафик у гейта новой активной серии (зритель видит: бар буфера новой серии
		// ползёт еле-еле, хотя скорость высокая — она уходит в догрузку прошлой). Поэтому
		// явно сбрасываем покусочные приоритеты неактивного файла в None. Граничные с
		// текущим куски восстановит prioritizeSequential ниже (он применяется последним).
		for p := f.BeginPieceIndex(); p < f.EndPieceIndex(); p++ {
			to.Piece(p).SetPriority(types.PiecePriorityNone)
		}
		f.SetPriority(types.PiecePriorityNone)
	}

	if currentIdx >= 0 {
		prioritizeSequential(to, files[currentIdx], currentIdx)
	}
}

// playheadAnchor — piece-индекс, с которого начинаются скользящее окно и
// Now-окно гейта. Свежий playhead (зритель читает файл с offset) якорит окна
// на позицию ЧТЕНИЯ; без него (фоновая догрузка, якорь протух, чужой файл) —
// начало файла, как раньше. Чистая функция для юнит-тестов.
func playheadAnchor(begin, end int, pieceLen, fileOff, playhead int64, hasPlayhead bool) int {
	if !hasPlayhead || pieceLen <= 0 || playhead <= 0 {
		return begin
	}
	a := int((fileOff + playhead) / pieceLen)
	if a < begin {
		return begin
	}
	if a >= end {
		// Якорь за последним куском файла (чтение самого хвоста) — окно от
		// последнего куска, чтобы не выродиться в пустой диапазон.
		return end - 1
	}
	return a
}

// tailPriorityBytes — хвост файла, который тянем с ТОП-приоритетом (Now): там
// контейнерный индекс MKV (Cues) / MP4 (moov), без него плеер не откроет файл,
// а гейт буферизации (ts.go ?stat) ждёт готовности именно хвоста. Совпадает с
// preloadTailBytes в контроллере. Раньше хвост шёл приоритетом High — НИЖЕ
// Readahead переднего окна (256 кусков), поэтому докачивался последним, бар
// буферизации замирал на ~20% и плеер стартовал лишь под конец загрузки.
const tailPriorityBytes = 8 << 20

// preloadStartNowBytes — стартовое окно файла, которое держим на приоритете Now.
// ЗЕРКАЛО controller.preloadWindowBytes (2% файла, кламп [96МБ, 300МБ]): gate
// буферизации (ts.go ?stat) ждёт готовности ровно этого окна + хвоста, поэтому
// именно их держим верхним приоритетом. При расхождении gate ждал бы кусок, кому
// мы не дали Now.
func preloadStartNowBytes(fileLen int64) int64 {
	w := fileLen / 50 // 2%
	if w < 96<<20 {
		w = 96 << 20
	}
	if w > 300<<20 {
		w = 300 << 20
	}
	return w
}

// prioritizeSequential выставляет приоритеты кусков активного файла так, чтобы
// gate буферизации открывался быстро И стрим не стопорился. Ключ — РАЗДЕЛЕНИЕ:
//
//   - Now — ТОЛЬКО ФИКСИРОВАННЫЕ куски гейта: старт-окно (первые preloadStartNowBytes
//     от начала файла) + хвост (контейнерный индекс MKV Cues / MP4 moov). Набор
//     фиксирован и НЕ пополняется по мере докачки, поэтому Now-пул конечен → все его
//     куски докачиваются и gate открывается. Это и есть лекарство от бага «бар виснет
//     на ~75%»: в старой версии верхний приоритет (Now) был у СКОЛЬЗЯЩЕГО фронт-окна,
//     которое вечно пополняло свою Now-группу кусками с меньшим индексом, а пикер при
//     равном Now берёт меньший индекс → хвост (и хвостовые куски старт-окна) никогда
//     не доходили до очереди и докачивались лишь под самый конец файла. Проверено
//     изоляцией: оставшись единственным Now, хвост качается мгновенно.
//   - Next/Readahead — СКОЛЬЗЯЩЕЕ окно стрима-вперёд (едет за фронтом докачки): тянет
//     тело последовательно, чтобы воспроизведение после старта не упиралось в буфер.
//     Оно НИЖЕ гейтовых Now, поэтому их не перетягивает; когда гейт докачан и куски
//     сняты с Now, Next-окно становится фактически верхним — на скорость стрима не
//     влияет.
//   - Normal — остальное тело.
//
// ЯКОРЬ: при живом стриме окна начинаются от playhead (позиции чтения плеера),
// а не от начала файла — перемотка/резюм с середины сдвигает ВСЮ закачку к
// точке просмотра (TorrServer-поведение). Пропущенное перед якорем докачает
// Normal-тело, когда окна опустеют.
func prioritizeSequential(to *torrent.Torrent, f *torrent.File, fileIdx int) {
	begin := f.BeginPieceIndex()
	end := f.EndPieceIndex()
	if end <= begin {
		f.SetPriority(types.PiecePriorityNormal)
		return
	}

	// Тело файла — Normal (докачивается, не стопорится).
	f.SetPriority(types.PiecePriorityNormal)

	// Сброс покусочных приоритетов прошлых тиков: якорь ЕЗДИТ за плеером, и
	// без сброса куски старого окна (Next/Readahead/Now) остались бы поднятыми
	// навсегда — зомби-окно у прошлой позиции крало бы полосу у нового.
	// Эффективный приоритет = max(файл, кусок): None здесь = «мнения нет»,
	// тело остаётся Normal за счёт файлового приоритета выше.
	for i := begin; i < end; i++ {
		to.Piece(i).SetPriority(types.PiecePriorityNone)
	}

	info := to.Info()
	pieceLen := int64(0)
	if info != nil {
		pieceLen = info.PieceLength
	}
	ph, hasPh := PlayheadFor(to.InfoHash(), fileIdx)
	anchor := playheadAnchor(begin, end, pieceLen, f.Offset(), ph, hasPh)

	// Скользящее окно стрима-вперёд ОТ ЯКОРЯ: первые незавершённые куски — Next,
	// дальше Readahead. Верхний приоритет здесь — Next, НЕ Now (см. док функции).
	placed := 0
	for i := anchor; i < end && placed < sequentialWindow; i++ {
		if to.Piece(i).State().Complete {
			continue
		}
		prio := types.PiecePriorityReadahead
		if placed < 24 {
			prio = types.PiecePriorityNext
		}
		to.Piece(i).SetPriority(prio)
		placed++
	}

	if info == nil || info.PieceLength <= 0 {
		return
	}

	// ГЕЙТ-куски — Now, ФИКСИРОВАННЫЙ набор, применяем ПОСЛЕДНИМ (перекрывает Next
	// скользящего окна на пересечении у якоря).
	// (1) старт-окно: preloadStartNowBytes ОТ ЯКОРЯ (при живом стриме = от точки
	// чтения; без стрима = от начала файла, как раньше).
	startNowEnd := anchor + int(preloadStartNowBytes(f.Length())/info.PieceLength) + 1
	if startNowEnd > end {
		startNowEnd = end
	}
	for i := anchor; i < startNowEnd; i++ {
		if !to.Piece(i).State().Complete {
			to.Piece(i).SetPriority(types.PiecePriorityNow)
		}
	}
	// (2) хвост: последние tailPriorityBytes файла (диапазон РОВНО как gate).
	tailBegin := f.Offset() + f.Length() - tailPriorityBytes
	tailStartPiece := int(tailBegin / info.PieceLength)
	if tailStartPiece < startNowEnd {
		tailStartPiece = startNowEnd // не пересекаемся со старт-окном
	}
	for i := tailStartPiece; i < end; i++ {
		if !to.Piece(i).State().Complete {
			to.Piece(i).SetPriority(types.PiecePriorityNow)
		}
	}
}
