// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

// Флоу API-ключей OMDb/Trakt из настроек (вводятся в UI Palinka):
// env — фолбэк, настройка приоритетнее; GET маскирует; round-trip маски
// GET→PATCH не затирает реальный ключ; пустая строка чистит (снова env).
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

func TestAPIKeysSettingsFlow(t *testing.T) {
	ctrl, cleanup := newTestController(t)
	defer cleanup()

	t.Setenv("PALINKACORE_OMDB_API_KEY", "env-omdb")
	t.Setenv("PALINKACORE_TRAKT_CLIENT_ID", "env-trakt")

	// Настройки пустые → env-фолбэк (headless-установки с .env).
	require.Equal(t, "env-omdb", ctrl.omdbAPIKey())
	require.Equal(t, "env-trakt", ctrl.traktClientID())

	// PATCH реальных значений из UI → настройка приоритетнее env.
	patch := api.Settings{
		OmdbAPIKey:    utils.Ptr("omdb-secret"),
		TraktClientID: utils.Ptr("trakt-id"),
	}
	rr := testutil.NewRequest().Patch("/api/v1/settings").WithJsonBody(patch).GoWithHTTPHandler(t, ctrl.router).Recorder
	require.Equal(t, http.StatusNoContent, rr.Code)
	require.Equal(t, "omdb-secret", ctrl.omdbAPIKey())
	require.Equal(t, "trakt-id", ctrl.traktClientID())

	// GET маскирует оба ключа — секреты не покидают сервер.
	rr = testutil.NewRequest().Get("/api/v1/settings").GoWithHTTPHandler(t, ctrl.router).Recorder
	require.Equal(t, http.StatusOK, rr.Code)
	var got api.Settings
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &got))
	require.Equal(t, secretRedactionMask, utils.Val(got.OmdbAPIKey))
	require.Equal(t, secretRedactionMask, utils.Val(got.TraktClientID))

	// Round-trip UI: прочитали маску, записали её же назад — реальные ключи целы.
	maskBack := api.Settings{OmdbAPIKey: got.OmdbAPIKey, TraktClientID: got.TraktClientID}
	rr = testutil.NewRequest().Patch("/api/v1/settings").WithJsonBody(maskBack).GoWithHTTPHandler(t, ctrl.router).Recorder
	require.Equal(t, http.StatusNoContent, rr.Code)
	require.Equal(t, "omdb-secret", ctrl.omdbAPIKey())
	require.Equal(t, "trakt-id", ctrl.traktClientID())

	// Пустая строка стирает ключ из настроек → снова env-фолбэк.
	clear := api.Settings{OmdbAPIKey: utils.Ptr(""), TraktClientID: utils.Ptr("")}
	rr = testutil.NewRequest().Patch("/api/v1/settings").WithJsonBody(clear).GoWithHTTPHandler(t, ctrl.router).Recorder
	require.Equal(t, http.StatusNoContent, rr.Code)
	require.Equal(t, "env-omdb", ctrl.omdbAPIKey())
	require.Equal(t, "env-trakt", ctrl.traktClientID())

	// Ключи переживают перечитывание из БД (persist в BBolt).
	fromDB, err := ctrl.db.GetSettings()
	require.NoError(t, err)
	require.Equal(t, "", utils.Val(fromDB.OmdbAPIKey))
	require.Equal(t, "", utils.Val(fromDB.TraktClientID))
}
