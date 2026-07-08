// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package controller

import (
	"context"
	"testing"
)

// Авария 2026-07-03: фронт шлёт lang=ru, прогрев ходил с ru-RU — два ключа
// кэша, пользователю доставался холодный. Ключ обязан сходиться.
func TestNormalizeHomeLang(t *testing.T) {
	cases := map[string]string{
		"ru":    "ru",
		"ru-RU": "ru",
		"ru_RU": "ru",
		"EN-us": "en",
		"":      defaultHomeLang,
		"  ru ": "ru",
	}
	for in, want := range cases {
		if got := normalizeHomeLang(in); got != want {
			t.Errorf("normalizeHomeLang(%q) = %q, want %q", in, got, want)
		}
	}
}

// Авария 2026-07-03: оборванная браузером холодная сборка дала 1 строку на
// 4 карточки, и она закэшировалась на 2 часа. Неполная лента (пустая или
// тонкая строка, отменённый контекст) обязана помечаться как негодная кэшу.
func TestAssembleHomeFeedCompleteness(t *testing.T) {
	mk := func(n int) []map[string]any {
		items := make([]map[string]any, n)
		for i := range items {
			items[i] = map[string]any{"id": i}
		}
		return items
	}

	full := []feedRow{
		{Key: "popular", Items: mk(100)},
		{Key: "movies", Items: mk(40)},
	}
	if feed, complete := assembleHomeFeed(full, nil); !complete || len(feed.Rows) != 2 {
		t.Fatalf("полная лента: complete=%v rows=%d, ожидал true/2", complete, len(feed.Rows))
	}

	// Пустая строка выпадает из ответа, лента негодна кэшу.
	holey := []feedRow{
		{Key: "popular", Items: mk(4)},
		{Key: "movies", Items: mk(0)},
	}
	feed, complete := assembleHomeFeed(holey, nil)
	if complete {
		t.Fatal("лента с пустой строкой не должна быть complete")
	}
	if len(feed.Rows) != 1 {
		t.Fatalf("пустая строка должна выпасть из ответа, rows=%d", len(feed.Rows))
	}

	// Тонкая строка (меньше homeRowFloor) — тоже деградация.
	thin := []feedRow{
		{Key: "popular", Items: mk(homeRowFloor - 1)},
		{Key: "movies", Items: mk(40)},
	}
	if _, complete := assembleHomeFeed(thin, nil); complete {
		t.Fatal("лента с тонкой строкой не должна быть complete")
	}

	// Отменённый контекст — сборку оборвали, кэшировать нельзя.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, complete := assembleHomeFeed(full, ctx.Err()); complete {
		t.Fatal("лента при отменённом контексте не должна быть complete")
	}
}
