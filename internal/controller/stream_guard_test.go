// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package controller

import (
	"errors"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/tri3gubki/palinkacore/internal/downloader"
)

// fakeReader — управляемый io.ReadSeeker: может блокироваться (имитация
// ожидания куска мёртвой раздачи) и возвращать ошибку (битый кэш).
type fakeReader struct {
	block   chan struct{} // если не nil — Read блокируется до close
	readErr error
	pos     int64
}

func (f *fakeReader) Read(p []byte) (int, error) {
	if f.block != nil {
		<-f.block
		return 0, errors.New("unblocked")
	}
	if f.readErr != nil {
		return 0, f.readErr
	}
	f.pos += int64(len(p))
	return len(p), nil
}

func (f *fakeReader) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
		f.pos = offset
	case io.SeekCurrent:
		f.pos += offset
	}
	return f.pos, nil
}

// Застрявший Read: сторож закрывает ридер, зависание не вечное.
func TestStreamGuardStallWatchdog(t *testing.T) {
	ih := metainfo.Hash{7}
	defer downloader.DropPlayhead(ih)

	fr := &fakeReader{block: make(chan struct{})}
	g := newStreamGuard(fr, ih, 0, 0, 1<<30, nil, nil)

	var closed atomic.Bool
	done := make(chan struct{})
	defer close(done)
	go watchStreamStall(g, done, func() {
		closed.Store(true)
		close(fr.block) // как reader.Close(): разблокирует застрявший Read
	}, slog.Default(), 50*time.Millisecond, 10*time.Millisecond)

	readDone := make(chan struct{})
	go func() {
		_, _ = g.Read(make([]byte, 4096)) // застрянет
		close(readDone)
	}()

	select {
	case <-readDone:
	case <-time.After(2 * time.Second):
		t.Fatal("сторож не оборвал застрявший Read за 2с")
	}
	if !closed.Load() {
		t.Fatal("closeReader не был вызван")
	}
}

// Быстрые Read-ы сторожа не триггерят (нет ложных обрывов).
func TestStreamGuardNoFalseStall(t *testing.T) {
	ih := metainfo.Hash{8}
	defer downloader.DropPlayhead(ih)

	fr := &fakeReader{}
	g := newStreamGuard(fr, ih, 0, 0, 1<<30, nil, nil)

	var closed atomic.Bool
	done := make(chan struct{})
	go watchStreamStall(g, done, func() { closed.Store(true) }, slog.Default(), 50*time.Millisecond, 10*time.Millisecond)

	for i := 0; i < 20; i++ {
		if _, err := g.Read(make([]byte, 1024)); err != nil {
			t.Fatalf("read %d: %v", i, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(done)
	if closed.Load() {
		t.Fatal("сторож оборвал живой стрим")
	}
}

// Ошибка чтения зовёт самолечение с позицией чтения; EOF — не зовёт.
func TestStreamGuardHealOnError(t *testing.T) {
	ih := metainfo.Hash{9}
	defer downloader.DropPlayhead(ih)

	var healedAt atomic.Int64
	healedAt.Store(-1)
	fr := &fakeReader{readErr: errors.New("read hole")}
	g := newStreamGuard(fr, ih, 0, 0, 1<<30, nil, func(pos int64) { healedAt.Store(pos) })

	if _, err := g.Seek(100<<20, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	_, _ = g.Read(make([]byte, 4096))
	if healedAt.Load() != 100<<20 {
		t.Fatalf("heal позван с %d, ожидал %d", healedAt.Load(), int64(100<<20))
	}

	// ПРЕЖДЕВРЕМЕННЫЙ EOF (позиция < длины файла) — это дыра в данных, лечим.
	healedAt.Store(-1)
	fr.readErr = io.EOF
	_, _ = g.Read(make([]byte, 4096))
	if healedAt.Load() == -1 {
		t.Fatal("преждевременный EOF (усечённый файл) должен звать самолечение")
	}

	// Честный EOF в самом конце файла — не лечим.
	healedAt.Store(-1)
	if _, err := g.Seek(1<<30, io.SeekStart); err != nil { // = fileLen
		t.Fatal(err)
	}
	_, _ = g.Read(make([]byte, 4096))
	if healedAt.Load() != -1 {
		t.Fatal("EOF на конце файла не должен звать самолечение")
	}
}

// Seek и линейное чтение двигают playhead-якорь в реестре загрузчика.
func TestStreamGuardPlayheadReporting(t *testing.T) {
	ih := metainfo.Hash{10}
	defer downloader.DropPlayhead(ih)

	fr := &fakeReader{}
	g := newStreamGuard(fr, ih, 3, 0, 10<<30, nil, nil)

	// Seek ставит якорь сразу.
	if _, err := g.Seek(2<<30, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if off, ok := downloader.PlayheadFor(ih, 3); !ok || off != 2<<30 {
		t.Fatalf("после Seek ожидал (2ГБ,true), получил (%d,%v)", off, ok)
	}

	// Линейное чтение двигает якорь по мере прохождения playheadStepBytes.
	buf := make([]byte, 4<<20)
	for i := 0; i < 3; i++ { // 12МБ > playheadStepBytes (8МБ)
		if _, err := g.Read(buf); err != nil {
			t.Fatal(err)
		}
	}
	off, ok := downloader.PlayheadFor(ih, 3)
	if !ok || off <= 2<<30 {
		t.Fatalf("якорь не сдвинулся чтением: (%d,%v)", off, ok)
	}
}

// rangeStartOffset: простая форма парсится, suffix/мусор — нет.
func TestRangeStartOffset(t *testing.T) {
	cases := map[string]int64{
		"bytes=0-":            0,
		"bytes=1048576-":      1048576,
		"bytes=500-999":       500,
		"bytes=100-200,300-":  100,
		"bytes=-500":          -1, // suffix-форма
		"":                    -1,
		"pieces=0-":           -1,
		"bytes=abc-":          -1,
	}
	for in, want := range cases {
		if got := rangeStartOffset(in); got != want {
			t.Errorf("rangeStartOffset(%q) = %d, want %d", in, got, want)
		}
	}
}
