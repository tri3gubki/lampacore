// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package controller

import (
	"testing"

	"github.com/tri3gubki/palinkacore/internal/api"
)

// Окно «эта серия + следующая» шагает по ВИДЕОФАЙЛАМ: в паках между сериями
// лежат сабы (репорт «Ван-Пис 1-130»: 130 mkv + 260 .ass; «сырое +1» целилось
// в субтитры — предзагрузка следующей серии умирала).
func TestWatchWindowSkipsNonVideo(t *testing.T) {
	files := []api.TorrentFile{
		{Path: "pack/Eng Sub/ep1.ass"},  // 0
		{Path: "pack/ep1.mkv"},          // 1
		{Path: "pack/Rus Sub/ep2.ass"},  // 2
		{Path: "pack/ep2.mkv"},          // 3
		{Path: "pack/ep3.mkv"},          // 4
	}
	cur, next := watchWindow(files, 1)
	if cur != 1 || next != 3 {
		t.Errorf("window от ep1.mkv: want (1,3), got (%d,%d)", cur, next)
	}
	cur, next = watchWindow(files, 3)
	if cur != 3 || next != 4 {
		t.Errorf("window от ep2.mkv: want (3,4), got (%d,%d)", cur, next)
	}
	// Последняя серия — следующего видео нет.
	if _, next = watchWindow(files, 4); next != -1 {
		t.Errorf("window от последней: want next=-1, got %d", next)
	}
}
