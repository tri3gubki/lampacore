// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package controller

import (
	"sync"
	"sync/atomic"

	"github.com/anacrolix/torrent/metainfo"
)

// Счётчик ЖИВЫХ стрим-ридеров по хешу (AUDIT-2026-07-09 S5/S6): пока зритель
// реально подключён к /stream или /hls, торрент нельзя ни выгружать из движка
// (3ч-janitor рвал непрерывный плейбек длинного фильма), ни вытеснять с диска
// (eviction под смотрящим на паузе >30 мин стирал данные из-под ридера).
// Пользовательское удаление НЕ блокируется — это осознанное действие.

// incActiveStream регистрирует ридер; возвращённый release идемпотентен.
func (c *Controller) incActiveStream(ih metainfo.Hash) func() {
	v, _ := c.activeStreams.LoadOrStore(ih, new(int32))
	n := v.(*int32)
	atomic.AddInt32(n, 1)
	var once sync.Once
	return func() { once.Do(func() { atomic.AddInt32(n, -1) }) }
}

// hasActiveStream — есть ли сейчас хоть один живой ридер этого торрента.
func (c *Controller) hasActiveStream(ih metainfo.Hash) bool {
	if v, ok := c.activeStreams.Load(ih); ok {
		return atomic.LoadInt32(v.(*int32)) > 0
	}
	return false
}
