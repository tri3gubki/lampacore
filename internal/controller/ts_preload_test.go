// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package controller

import (
	"testing"

	"github.com/anacrolix/torrent/metainfo"
)

// Инварианты преload-окон (BUGS.md №3): окно прогрева обязано клампиться к
// границам файла — особенно на файлах МЕНЬШЕ минимального окна (96МБ), где
// «окно» формально больше всего файла (герметичный стенд, файлы ~12МБ).
func TestPreloadFileWindows_Clamp(t *testing.T) {
	const pieceLen = 256 << 10

	mkInfo := func(total int64) *metainfo.Info {
		n := (total + pieceLen - 1) / pieceLen
		return &metainfo.Info{
			PieceLength: pieceLen,
			Pieces:      make([]byte, 20*n),
		}
	}

	cases := []struct {
		name    string
		fileLen int64
		offset  int64
	}{
		{"файл 12МБ меньше окна 96МБ", 12 << 20, 0},
		{"файл 12МБ, перемотка в середину", 12 << 20, 6 << 20},
		{"файл 12МБ, перемотка в самый конец", 12 << 20, 12 << 20},
		{"файл 10ГБ, старт", 10 << 30, 0},
		{"файл 10ГБ, перемотка около конца", 10 << 30, 10<<30 - 4<<20},
		{"пустой файл", 0, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			info := mkInfo(tc.fileLen)
			numPieces := info.NumPieces()
			start, tail := preloadFileWindows(info, 0, tc.fileLen, tc.offset)

			for label, w := range map[string][2]int{"start": start, "tail": tail} {
				if w[0] > w[1] {
					t.Errorf("%s: перевёрнутый диапазон %v", label, w)
				}
				if w[0] < 0 || w[1] > numPieces {
					t.Errorf("%s: диапазон %v вне [0..%d]", label, w, numPieces)
				}
			}
			// Хвост не пересекается со стартовым окном.
			if tail[0] < start[1] {
				t.Errorf("хвост %v пересекает старт-окно %v", tail, start)
			}
		})
	}
}

// preloadWindowBytes: 2% файла, кламп [96МБ, 300МБ] — окно никогда не меньше
// минимума (кламп к размеру файла делает preloadFileWindows, не эта функция).
func TestPreloadWindowBytes(t *testing.T) {
	cases := []struct {
		fileLen int64
		want    int64
	}{
		{12 << 20, 96 << 20},        // маленький файл → минимум окна
		{1 << 30, 96 << 20},         // 1ГБ: 2% = 20МБ < 96МБ → минимум
		{10 << 30, (10 << 30) / 50}, // 10ГиБ: 2% ≈ 214.7МБ (в пределах клампа)
		{100 << 30, 300 << 20},      // 100ГБ: 2% = 2ГБ → потолок 300МБ
	}
	for _, tc := range cases {
		if got := preloadWindowBytes(tc.fileLen); got != tc.want {
			t.Errorf("preloadWindowBytes(%d) = %d, ожидал %d", tc.fileLen, got, tc.want)
		}
	}
}
