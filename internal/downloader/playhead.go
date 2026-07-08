// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package downloader

import (
	"sync"
	"time"

	"github.com/anacrolix/torrent/metainfo"
)

// Реестр playhead — где СЕЙЧАС читает плеер (байт-офсет внутри файла).
// Контроллер обновляет его из стрим-ридера (Range-запрос, Seek, прогресс
// чтения); prioritizeSequential якорит скользящее окно и Now-окно гейта на
// эту позицию, а не на начало файла. Без якоря перемотка/резюм с середины
// делили полосу пополам: ридер тянул куски у точки чтения, фоновый загрузчик —
// у начала файла (TorrServer-опыт требует, чтобы закачка ехала ЗА зрителем).
//
// Package-level синглтон: процесс один, торрент-клиент один; прокидывание
// через все сигнатуры (controller и downloader зовут ApplyFilePriorities
// напрямую) раздуло бы API без выгоды.

// playheadTTL — сколько живёт якорь без обновлений. Плеер на долгой паузе
// перестаёт читать сокет → якорь протухает → фон возвращается к
// последовательной догрузке с начала; первый же Read после паузы ставит
// якорь обратно (per-request resumeForStreaming пересчитает приоритеты).
const playheadTTL = 15 * time.Minute

type playheadEntry struct {
	fileIndex int
	offset    int64
	at        time.Time
}

var (
	playheadMu sync.RWMutex
	playheads  = map[metainfo.Hash]playheadEntry{}
)

// SetPlayhead запоминает позицию чтения файла fileIndex (байт-офсет ВНУТРИ
// файла). Зовётся часто (прогресс чтения) — только запись в map под мьютексом.
func SetPlayhead(ih metainfo.Hash, fileIndex int, offset int64) {
	if offset < 0 {
		offset = 0
	}
	playheadMu.Lock()
	playheads[ih] = playheadEntry{fileIndex: fileIndex, offset: offset, at: time.Now()}
	playheadMu.Unlock()
}

// PlayheadFor возвращает свежий якорь для файла fileIndex торрента ih.
// ok=false: якоря нет, он протух или относится к другому файлу раздачи.
func PlayheadFor(ih metainfo.Hash, fileIndex int) (offset int64, ok bool) {
	playheadMu.RLock()
	e, exists := playheads[ih]
	playheadMu.RUnlock()
	if !exists || e.fileIndex != fileIndex || time.Since(e.at) > playheadTTL {
		return 0, false
	}
	return e.offset, true
}

// DropPlayhead забывает якорь (удаление торрента).
func DropPlayhead(ih metainfo.Hash) {
	playheadMu.Lock()
	delete(playheads, ih)
	playheadMu.Unlock()
}
