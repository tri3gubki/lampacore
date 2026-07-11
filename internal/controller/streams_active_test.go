// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package controller

import (
	"testing"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/stretchr/testify/require"
)

// Регрессия AUDIT-2026-07-09 S5/S6: счётчик живых стрим-ридеров — janitor и
// eviction не должны трогать торрент под зрителем.
func TestActiveStreamCounter(t *testing.T) {
	ctrl, cleanup := newTestController(t)
	defer cleanup()

	ih := metainfo.NewHashFromHex("dd8255ecdc7ca55fb0bbf81323d87062db1f6d1c")
	require.False(t, ctrl.hasActiveStream(ih))

	rel1 := ctrl.incActiveStream(ih)
	rel2 := ctrl.incActiveStream(ih)
	require.True(t, ctrl.hasActiveStream(ih))

	rel1()
	rel1() // release идемпотентен — двойной вызов не уводит счётчик в минус
	require.True(t, ctrl.hasActiveStream(ih), "второй ридер ещё жив")

	rel2()
	require.False(t, ctrl.hasActiveStream(ih))
}
