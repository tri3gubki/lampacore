// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package controller

import (
	"errors"
	"reflect"
	"testing"

	"github.com/anacrolix/torrent/metainfo"
)

func TestMatchExternalAudio(t *testing.T) {
	// Реальная структура ext-раздачи «Доктор Стоун S4»: видео + рус-озвучка
	// отдельными .mka (тот же стебель имени), + .ass-сабы (НЕ аудио).
	files := []string{
		"Dr.Stone.S04.WEB-DL.1080p/[BudLightSubs] Dr. Stone S4 - 01 [1080p].mkv",
		"Dr.Stone.S04.WEB-DL.1080p/[BudLightSubs] Dr. Stone S4 - 02 [1080p].mkv",
		"Dr.Stone.S04.WEB-DL.1080p/RUS Sound/Crunchyroll/[BudLightSubs] Dr. Stone S4 - 01 [1080p].mka",
		"Dr.Stone.S04.WEB-DL.1080p/RUS Sound/Crunchyroll/[BudLightSubs] Dr. Stone S4 - 02 [1080p].mka",
		"Dr.Stone.S04.WEB-DL.1080p/RUS Sound/AniLibria/[BudLightSubs] Dr. Stone S4 - 01 [1080p].mka",
		"Dr.Stone.S04.WEB-DL.1080p/RUS Subs/Crunchyroll/[BudLightSubs] Dr. Stone S4 - 01 [1080p].ass",
	}

	t.Run("matches both audio variants of the same episode by name stem", func(t *testing.T) {
		got := matchExternalAudio(files[0], files)
		want := []string{
			"Dr.Stone.S04.WEB-DL.1080p/RUS Sound/AniLibria/[BudLightSubs] Dr. Stone S4 - 01 [1080p].mka",
			"Dr.Stone.S04.WEB-DL.1080p/RUS Sound/Crunchyroll/[BudLightSubs] Dr. Stone S4 - 01 [1080p].mka",
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("ep01 audio mismatch\n got=%v\nwant=%v", got, want)
		}
	})

	t.Run("does not cross-match other episodes", func(t *testing.T) {
		got := matchExternalAudio(files[1], files) // ep 02
		for _, g := range got {
			if !contains(g, "- 02 ") {
				t.Errorf("ep02 picked up a non-ep02 track: %q", g)
			}
		}
		if len(got) != 1 {
			t.Errorf("ep02 want 1 audio, got %d (%v)", len(got), got)
		}
	})

	t.Run("subs (.ass) are not treated as audio", func(t *testing.T) {
		for _, g := range matchExternalAudio(files[0], files) {
			if contains(g, ".ass") {
				t.Errorf("subtitle leaked into audio match: %q", g)
			}
		}
	})

	t.Run("no external audio → empty", func(t *testing.T) {
		plain := []string{"Show/ep01.mkv", "Show/ep02.mkv"}
		if got := matchExternalAudio(plain[0], plain); len(got) != 0 {
			t.Errorf("want no audio for plain release, got %v", got)
		}
	})
}

// Регрессия AUDIT-2026-07-09 S4: ошибочная HLS-сессия не должна залипать до
// 30-мин reaper'а — hlsDropSession убирает её сразу (ретрай начнёт заново),
// но НЕ трогает свежую сессию, успевшую занять тот же ключ.
func TestHLSDropSessionAllowsImmediateRetry(t *testing.T) {
	ih := metainfo.NewHashFromHex("dd8255ecdc7ca55fb0bbf81323d87062db1f6d1c")
	key := ih.HexString() + ":3"
	defer hlsSessions.Delete(key)

	bad := &hlsSession{err: errors.New("gotinfo timeout")}
	hlsSessions.Store(key, bad)
	hlsDropSession(ih, 3, bad)
	if _, loaded := hlsSessions.Load(key); loaded {
		t.Fatalf("ошибочная сессия должна удаляться сразу")
	}

	// Свежая сессия ретрая уже на месте — повторный drop СТАРОЙ её не сносит.
	fresh := &hlsSession{}
	hlsSessions.Store(key, fresh)
	hlsDropSession(ih, 3, bad)
	v, loaded := hlsSessions.Load(key)
	if !loaded || v != any(fresh) {
		t.Fatalf("CompareAndDelete не должен трогать чужую сессию")
	}
}

func contains(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
