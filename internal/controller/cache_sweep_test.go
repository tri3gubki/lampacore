// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package controller

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// Свип кеша карточек: протухшие записи удаляются, живые остаются.
func TestSweepCardCache(t *testing.T) {
	now := time.Now()

	cardCacheMu.Lock()
	saved := cardCache
	cardCache = map[string]cardEntry{
		"movie:1:ru": {exp: now.Add(-time.Minute)}, // протухла
		"movie:2:ru": {exp: now.Add(time.Hour)},    // живая
	}
	sweepCardCacheLocked(now)
	got := make([]string, 0, len(cardCache))
	for k := range cardCache {
		got = append(got, k)
	}
	cardCache = saved
	cardCacheMu.Unlock()

	assert.Equal(t, []string{"movie:2:ru"}, got)
}

// Свип кеша главной: протухшее живёт grace-период (stale-while-revalidate),
// удаляется только протухшее дольше homeStaleGrace назад (мусорные ?lang=).
func TestSweepHomeCache(t *testing.T) {
	now := time.Now()

	homeCacheMu.Lock()
	saved := homeCache
	homeCache = map[string]homeFeedEntry{
		"ru-RU": {exp: now.Add(-time.Hour)},                    // протухла, но в grace — остаётся
		"junk":  {exp: now.Add(-homeStaleGrace - time.Minute)}, // за grace — удаляется
		"en-US": {exp: now.Add(homeFeedTTL)},                   // живая
	}
	sweepHomeCacheLocked(now)
	_, ruOK := homeCache["ru-RU"]
	_, junkOK := homeCache["junk"]
	_, enOK := homeCache["en-US"]
	homeCache = saved
	homeCacheMu.Unlock()

	assert.True(t, ruOK, "запись в grace-периоде должна пережить свип")
	assert.False(t, junkOK, "запись за grace-периодом должна удалиться")
	assert.True(t, enOK)
}
