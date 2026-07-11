// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

// stream_guard.go — обёртка стрим-ридера /stream. Три задачи:
//
//  1. PLAYHEAD: сообщает загрузчику позицию чтения (Range-старт, Seek, прогресс
//     Read) — скользящее окно закачки едет ЗА плеером (перемотка в холодную
//     середину не борется с фоном у начала файла).
//  2. СТОРОЖ: Read, застрявший дольше streamStallTimeout (умершая раздача,
//     кусок не приходит), принудительно закрывается — клиент получает обрыв и
//     ретраит Range вместо вечного зависания на сокете без байтов.
//  3. САМОЛЕЧЕНИЕ: ошибка чтения на «готовом» по piece-completion куске
//     (усечённый/удалённый руками файл, сбой диска) → VerifyData затронутых
//     кусков → хэш не сойдётся → куски перекачиваются; ретрай плеера играет.
package controller

import (
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/tri3gubki/palinkacore/internal/downloader"
)

const (
	// streamStallTimeout — сколько Read может ждать кусок, прежде чем сторож
	// оборвёт стрим. 2 минуты: живой-но-медленный своп успевает, мёртвый — нет.
	streamStallTimeout = 2 * time.Minute
	// stallCheckEvery — период проверки сторожа.
	stallCheckEvery = 15 * time.Second
	// playheadStepBytes — как часто двигаем playhead по мере линейного чтения
	// (реже — дешевле; окно загрузчика всё равно с запасом сотни МБ).
	playheadStepBytes = 8 << 20
	// playheadKickBytes — скачок Seek, после которого будим загрузчик сразу,
	// не дожидаясь 20с тика (большая перемотка должна подхватываться мгновенно).
	playheadKickBytes = 64 << 20
	// healPieceMinInterval — не перепроверять один кусок чаще: VerifyData
	// читает и хэширует кусок, шторм проверок на мёртвом диске бессмыслен.
	healPieceMinInterval = 5 * time.Minute
)

// streamGuard реализует io.ReadSeeker поверх torrent.Reader (нужны только
// Read/Seek — берём узкий интерфейс, он же упрощает юнит-тесты; Close делает
// closeReader в streamFile).
type streamGuard struct {
	inner   io.ReadSeeker
	ih      metainfo.Hash
	fileIdx int
	fileOff int64 // смещение файла в торренте
	fileLen int64
	kick    func()                 // разбудить загрузчик (nil-safe)
	heal    func(fileOffset int64) // самолечение по ошибке чтения (nil-safe)

	pos        int64        // позиция чтения ВНУТРИ файла (после Seek/Read)
	lastSetPos int64        // позиция последнего SetPlayhead
	readStart  atomic.Int64 // unixnano начала активного Read; 0 = не в Read
}

func newStreamGuard(inner io.ReadSeeker, ih metainfo.Hash, fileIdx int, fileOff, fileLen int64, kick func(), heal func(int64)) *streamGuard {
	return &streamGuard{
		inner:      inner,
		ih:         ih,
		fileIdx:    fileIdx,
		fileOff:    fileOff,
		fileLen:    fileLen,
		kick:       kick,
		heal:       heal,
		lastSetPos: -playheadStepBytes, // первый Read сразу ставит якорь
	}
}

func (g *streamGuard) Read(p []byte) (int, error) {
	g.readStart.Store(time.Now().UnixNano())
	n, err := g.inner.Read(p)
	g.readStart.Store(0)

	if n > 0 {
		g.pos += int64(n)
		if g.pos-g.lastSetPos >= playheadStepBytes {
			downloader.SetPlayhead(g.ih, g.fileIdx, g.pos)
			g.lastSetPos = g.pos
		}
	}
	// Лечим и явные ошибки чтения, и ПРЕЖДЕВРЕМЕННЫЙ EOF (усечённый файл может
	// отдать чистый io.EOF до конца файла — piece completion при этом «готово»).
	if err != nil && g.heal != nil && (err != io.EOF || g.pos < g.fileLen) {
		g.heal(g.pos)
	}
	return n, err
}

func (g *streamGuard) Seek(offset int64, whence int) (int64, error) {
	n, err := g.inner.Seek(offset, whence)
	if err != nil {
		return n, err
	}
	// Служебный Seek(0, End): http.ServeContent так измеряет размер файла на
	// КАЖДЫЙ запрос — это не позиция плеера. Якорь playhead от него мгновенно
	// улетал в EOF (окно закачки дёргалось в хвост на тик) + лишний Kick
	// (AUDIT-2026-07-09 S11б). Позицию учитываем, якорь не трогаем.
	if whence == io.SeekEnd && offset == 0 {
		g.pos = n
		return n, err
	}
	jump := n - g.pos
	if jump < 0 {
		jump = -jump
	}
	g.pos = n
	// Seek редкий (Range-запрос/перемотка) — якорь ставим сразу.
	downloader.SetPlayhead(g.ih, g.fileIdx, g.pos)
	g.lastSetPos = g.pos
	if jump >= playheadKickBytes && g.kick != nil {
		g.kick()
	}
	return n, err
}

// stalledSince — если Read сейчас заблокирован, с какого момента; иначе zero.
func (g *streamGuard) stalledSince() time.Time {
	s := g.readStart.Load()
	if s == 0 {
		return time.Time{}
	}
	return time.Unix(0, s)
}

// watchStreamStall — сторож: пока стрим жив (done не закрыт), проверяет, не
// застрял ли Read дольше timeout, и тогда закрывает ридер (Close разблокирует
// Read с ошибкой; http-копирование обрывается; ретрай Range плеера заново
// поднимет приоритеты). Отдельная горутина на стрим. timeout/every — параметры
// для тестов; боевые вызовы передают streamStallTimeout/stallCheckEvery.
func watchStreamStall(g *streamGuard, done <-chan struct{}, closeReader func(), logger *slog.Logger, timeout, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-done:
			return
		case <-t.C:
			since := g.stalledSince()
			if since.IsZero() || time.Since(since) < timeout {
				continue
			}
			logger.Warn("stream: чтение застряло, обрываю ридер (сторож)",
				"hash", g.ih.HexString(), "file", g.fileIdx, "offset", g.pos,
				"stalled", time.Since(since).Round(time.Second).String())
			closeReader()
			return
		}
	}
}

// --- самолечение битого кэша ---

var (
	healMu   sync.Mutex
	healLast = map[metainfo.Hash]map[int]time.Time{} // hash → piece → когда проверяли
)

// healStreamRead — ошибка чтения из storage на пути стрима: piece completion
// говорит «готово», а данных нет (файл усечён/удалён, сбой диска). Перепро-
// веряем хэш затронутых кусков (VerifyData) — несовпадение помечает кусок
// незавершённым, и загрузчик перекачивает его. Работает асинхронно, с
// rate-limit на кусок (healPieceMinInterval).
func (c *Controller) healStreamRead(to *torrent.Torrent, fileOff, fileLen, fileReadPos int64) {
	info := to.Info()
	if info == nil || info.PieceLength <= 0 {
		return
	}
	ih := to.InfoHash()
	globalOff := fileOff + fileReadPos
	first := int(globalOff / info.PieceLength)
	// Окно лечения: кусок точки чтения + запас вперёд. Усечение/дыра обычно
	// накрывает МНОГО кусков подряд — лечим пачкой, чтобы у ретрая плеера был
	// разбег, а не по 1 куску за обрыв. VerifyData на отсутствующих данных
	// падает быстро (ошибка чтения, без хэширования) — пачка дешёвая.
	last := first + 15
	fileEndPiece := int((fileOff + fileLen - 1) / info.PieceLength)
	if last > fileEndPiece {
		last = fileEndPiece
	}
	numPieces := info.NumPieces()

	var toVerify []int
	now := time.Now()
	healMu.Lock()
	perPiece := healLast[ih]
	if perPiece == nil {
		perPiece = map[int]time.Time{}
		healLast[ih] = perPiece
	}
	for p := first; p <= last && p < numPieces; p++ {
		if p < 0 {
			continue
		}
		if now.Sub(perPiece[p]) < healPieceMinInterval {
			continue
		}
		perPiece[p] = now
		toVerify = append(toVerify, p)
	}
	healMu.Unlock()

	if len(toVerify) == 0 {
		return
	}
	c.logger.Warn("stream: ошибка чтения на готовом куске — перепроверяю хэши (самолечение)",
		"hash", ih.HexString(), "pieces", toVerify)
	go func() {
		for _, p := range toVerify {
			// VerifyData синхронно читает и хэширует кусок; при несовпадении
			// или отсутствии данных кусок помечается незавершённым и уходит
			// в перекачку.
			if err := to.Piece(p).VerifyData(); err != nil {
				c.logger.Warn("stream: verify куска не удался", "hash", ih.HexString(), "piece", p, "err", err)
			}
		}
		if c.downloader != nil {
			c.downloader.Kick()
		}
	}()
}

// dropHealState — при удалении торрента чистим rate-limit самолечения.
func dropHealState(ih metainfo.Hash) {
	healMu.Lock()
	delete(healLast, ih)
	healMu.Unlock()
}

// rangeStartOffset — начало простого Range-заголовка «bytes=N-…» (первый
// диапазон). -1, если заголовка нет или форма другая (suffix «bytes=-N»,
// мультидиапазон разберёт сам ServeContent — для якоря хватает простой формы,
// которой пользуются все реальные плееры).
func rangeStartOffset(rangeHeader string) int64 {
	const pfx = "bytes="
	if !strings.HasPrefix(rangeHeader, pfx) {
		return -1
	}
	spec := strings.TrimPrefix(rangeHeader, pfx)
	if i := strings.IndexByte(spec, ','); i >= 0 {
		spec = spec[:i]
	}
	dash := strings.IndexByte(spec, '-')
	if dash <= 0 { // пусто или suffix-форма «-N»
		return -1
	}
	n, err := strconv.ParseInt(strings.TrimSpace(spec[:dash]), 10, 64)
	if err != nil || n < 0 {
		return -1
	}
	return n
}
