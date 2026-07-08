// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

// Кнопки «Проверить» (без сети — только детерминированные ветки «не задано»)
// и персист флага мастера первого запуска onboarding_done.
package controller

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/oapi-codegen/testutil"
	"github.com/stretchr/testify/require"
	"github.com/tri3gubki/palinkacore/internal/api"
	"github.com/tri3gubki/palinkacore/internal/utils"
)

func TestVerifyEndpointUnconfigured(t *testing.T) {
	ctrl, cleanup := newTestController(t)
	defer cleanup()

	// Ключи/креды не заданы нигде (env чистим на время теста).
	t.Setenv("PALINKACORE_OMDB_API_KEY", "")
	t.Setenv("PALINKACORE_TRAKT_CLIENT_ID", "")
	t.Setenv("PALINKACORE_CARDIGANN_KINOZAL_USERNAME", "")
	t.Setenv("PALINKACORE_CARDIGANN_KINOZAL_PASSWORD", "")

	for what, wantSub := range map[string]string{
		"omdb":    "не задан",
		"trakt":   "не задан",
		"kinozal": "не заданы",
	} {
		rr := testutil.NewRequest().Get("/api/v1/verify?what="+what).GoWithHTTPHandler(t, ctrl.router).Recorder
		require.Equal(t, http.StatusOK, rr.Code, what)
		var res verifyResult
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &res), what)
		require.False(t, res.OK, what)
		require.Contains(t, res.Message, wantSub, what)
	}

	// Неизвестная цель — 400, а не молчаливый ok.
	rr := testutil.NewRequest().Get("/api/v1/verify?what=nope").GoWithHTTPHandler(t, ctrl.router).Recorder
	require.Equal(t, http.StatusBadRequest, rr.Code)
}

func TestOnboardingDonePersists(t *testing.T) {
	ctrl, cleanup := newTestController(t)
	defer cleanup()

	// Свежая установка: флага нет.
	rr := testutil.NewRequest().Get("/api/v1/settings").GoWithHTTPHandler(t, ctrl.router).Recorder
	require.Equal(t, http.StatusOK, rr.Code)
	var got api.Settings
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &got))
	require.Nil(t, got.OnboardingDone)

	// Мастер пройден (или пропущен) → PATCH true → сохраняется в БД.
	patch := api.Settings{OnboardingDone: utils.Ptr(true)}
	rr = testutil.NewRequest().Patch("/api/v1/settings").WithJsonBody(patch).GoWithHTTPHandler(t, ctrl.router).Recorder
	require.Equal(t, http.StatusNoContent, rr.Code)

	fromDB, err := ctrl.db.GetSettings()
	require.NoError(t, err)
	require.True(t, utils.Val(fromDB.OnboardingDone))
}
