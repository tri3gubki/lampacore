// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package controller

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tri3gubki/palinkacore/internal/api"
	"github.com/tri3gubki/palinkacore/internal/utils"
)

// Регрессия AUDIT-2026-07-09 P1: провайдеры живут в providerCache — cardigann-
// сессия (cookie jar) переживает запросы, логин в трекер не выполняется на
// каждый некэшированный поиск/скачивание. Смена кредов пересобирает провайдер.
func TestProviderCacheReuseAndRebuild(t *testing.T) {
	ctrl, cleanup := newTestController(t)
	defer cleanup()

	src := api.SearchSource{
		ID: "kinozal", Type: api.Cardigann, Enabled: utils.Ptr(true),
		Username: utils.Ptr("user"), Password: utils.Ptr("pass"),
	}
	p1 := ctrl.providerForSource(src)
	require.NotNil(t, p1)

	// Тот же конфиг → ТОТ ЖЕ живой провайдер (сессия сохранена).
	p2 := ctrl.providerForSource(src)
	require.Same(t, p1, p2)

	// Смена пароля → fingerprint другой → свежий провайдер.
	src.Password = utils.Ptr("new-pass")
	p3 := ctrl.providerForSource(src)
	require.NotNil(t, p3)
	require.NotSame(t, p1, p3)

	// Возврат прежних кредов… это уже НОВЫЙ fingerprint относительно p3 —
	// пересобирается опять (кэш хранит один вариант на источник).
	src.Password = utils.Ptr("pass")
	p4 := ctrl.providerForSource(src)
	require.NotSame(t, p3, p4)

	// providerForIndexer («Скачать» → настоящий .torrent) видит ту же сессию.
	ctrl.mu.Lock()
	ctrl.settings.SearchSources = &[]api.SearchSource{src}
	ctrl.mu.Unlock()
	require.Same(t, p4, ctrl.providerForIndexer("kinozal"))
}
