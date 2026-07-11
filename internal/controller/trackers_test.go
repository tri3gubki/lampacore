// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package controller

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestMergeDedupTrackers(t *testing.T) {
	tests := []struct {
		name  string
		lists [][]string
		want  []string
	}{
		{"empty", nil, nil},
		{"single", [][]string{{"a", "b"}}, []string{"a", "b"}},
		{"dedup within list", [][]string{{"a", "a", "b"}}, []string{"a", "b"}},
		{
			"dedup across lists, order = first seen",
			[][]string{{"live1", "common"}, {"common", "fb1"}},
			[]string{"live1", "common", "fb1"},
		},
		{"trims and skips blanks", [][]string{{" a ", "", "  ", "b"}}, []string{"a", "b"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, mergeDedupTrackers(tc.lists...))
		})
	}
}

// fallbackTrackers должен быть непустым и без повторов — это гарантия, что
// доп-трекеры есть всегда, даже когда live-фетч недоступен на старте.
func TestFallbackTrackersSane(t *testing.T) {
	assert.NotEmpty(t, fallbackTrackers)
	assert.Equal(t, fallbackTrackers, mergeDedupTrackers(fallbackTrackers),
		"fallbackTrackers содержит повторы/пустые")
}
