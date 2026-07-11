// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package downloader

import (
	"testing"

	"github.com/anacrolix/torrent/metainfo"
)

func TestPlayheadRegistry(t *testing.T) {
	ih := metainfo.Hash{1}
	defer DropPlayhead(ih)

	if _, ok := PlayheadFor(ih, 0); ok {
		t.Fatal("пустой реестр не должен отдавать якорь")
	}

	SetPlayhead(ih, 2, 1<<30)
	if off, ok := PlayheadFor(ih, 2); !ok || off != 1<<30 {
		t.Fatalf("ожидал (1ГБ,true), получил (%d,%v)", off, ok)
	}
	// Другой файл той же раздачи — якорь не его.
	if _, ok := PlayheadFor(ih, 3); ok {
		t.Fatal("якорь чужого файла не должен отдаваться")
	}

	// Отрицательный офсет нормализуется.
	SetPlayhead(ih, 2, -5)
	if off, ok := PlayheadFor(ih, 2); !ok || off != 0 {
		t.Fatalf("ожидал (0,true), получил (%d,%v)", off, ok)
	}

	DropPlayhead(ih)
	if _, ok := PlayheadFor(ih, 2); ok {
		t.Fatal("после Drop якоря быть не должно")
	}
}

// Якорь окон закачки: свежий playhead двигает окно к позиции чтения,
// отсутствие/протухание — к началу файла (старое поведение).
func TestPlayheadAnchor(t *testing.T) {
	const pieceLen = int64(1 << 20) // 1МБ
	// Файл: куски [100, 200), смещение файла в торренте 100МБ.
	begin, end := 100, 200
	fileOff := int64(100) << 20

	cases := []struct {
		name     string
		playhead int64
		has      bool
		want     int
	}{
		{"нет якоря — начало файла", 0, false, 100},
		{"нулевой якорь — начало файла", 0, true, 100},
		{"середина файла", 50 << 20, true, 150},
		{"чтение у самого конца — последний кусок", 99<<20 + 12345, true, 199},
		{"за концом файла — кламп в последний кусок", 500 << 20, true, 199},
	}
	for _, tc := range cases {
		if got := playheadAnchor(begin, end, pieceLen, fileOff, tc.playhead, tc.has); got != tc.want {
			t.Errorf("%s: anchor=%d, want %d", tc.name, got, tc.want)
		}
	}

	// Вырожденный pieceLen не делит на ноль.
	if got := playheadAnchor(begin, end, 0, fileOff, 10<<20, true); got != begin {
		t.Errorf("pieceLen=0: anchor=%d, want begin=%d", got, begin)
	}
}
