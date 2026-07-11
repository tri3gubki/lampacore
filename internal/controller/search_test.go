// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/oapi-codegen/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tri3gubki/palinkacore/internal/api"
	"github.com/tri3gubki/palinkacore/internal/utils"
)

// jacredSample — ответ /api/v1.0/torrents в формате mytracker (jacred-протокол).
const jacredSample = `[
  {"title":"A 2160p","tracker":"trk","size":5000,"sid":5,"pir":1,"magnet":"magnet:?xt=urn:btih:1111111111111111111111111111111111111111","createTime":"2026-01-01T00:00:00"},
  {"title":"B 1080p","tracker":"trk","size":2000,"sid":99,"pir":2,"magnet":"magnet:?xt=urn:btih:2222222222222222222222222222222222222222","createTime":"2026-01-01T00:00:00"}
]`

// withSearchJacred указывает поисковые настройки контроллера на мок mytracker.
func withSearchJacred(url, apiKey string) testControllerOpt {
	return func(c *Controller) {
		c.settings.SearchSources = &[]api.SearchSource{
			{ID: "mock", Type: api.Jacred, Enabled: utils.Ptr(true), URL: utils.Ptr(url), APIKey: utils.Ptr(apiKey)},
		}
	}
}

func TestSearchEndpoint(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1.0/torrents", r.URL.Path)
		assert.Equal(t, "Sintel", r.URL.Query().Get("search"))
		_, _ = w.Write([]byte(jacredSample))
	}))
	defer srv.Close()

	ctrl, cleanup := newTestController(t, withSearchJacred(srv.URL, "the-key"))
	defer cleanup()

	rr := doGet(t, ctrl.router, "/api/v1/search?query=Sintel&type=moviesearch")
	require.Equal(t, http.StatusOK, rr.Code)

	var resp api.SearchResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))

	require.Len(t, resp.Results, 2)
	// Ranked by seeders desc: B (99) before A (5).
	assert.Equal(t, "B 1080p", resp.Results[0].Title)
	assert.Equal(t, 99, utils.Val(resp.Results[0].Seeders))
	assert.Equal(t, "1111111111111111111111111111111111111111", utils.Val(resp.Results[1].InfoHash))

	require.Len(t, resp.Sources, 1)
	assert.Equal(t, "mock", resp.Sources[0].ID)
	assert.Equal(t, 2, resp.Sources[0].ResultsCount)
	assert.Nil(t, resp.Sources[0].Error)
}

func TestSearchEndpointFanOutMultipleSources(t *testing.T) {
	// Два jacred-источника: слабый (10 сидов) и сильный (80 сидов).
	weak := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[{"title":"From Weak","tracker":"trkW","size":1000,"sid":10,"pir":0,"magnet":"magnet:?xt=urn:btih:1111111111111111111111111111111111111111","createTime":"2026-01-01T00:00:00"}]`))
	}))
	defer weak.Close()

	strong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[{"title":"From Strong","tracker":"trkS","size":2000,"sid":80,"pir":0,"magnet":"magnet:?xt=urn:btih:2222222222222222222222222222222222222222","createTime":"2026-01-01T00:00:00"}]`))
	}))
	defer strong.Close()

	opt := func(c *Controller) {
		c.settings.SearchSources = &[]api.SearchSource{
			{ID: "w", Type: api.Jacred, Enabled: utils.Ptr(true), URL: utils.Ptr(weak.URL)},
			{ID: "s", Type: api.Jacred, Enabled: utils.Ptr(true), URL: utils.Ptr(strong.URL)},
		}
	}
	ctrl, cleanup := newTestController(t, opt)
	defer cleanup()

	rr := doGet(t, ctrl.router, "/api/v1/search?query=Dune")
	require.Equal(t, http.StatusOK, rr.Code)

	var resp api.SearchResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))

	require.Len(t, resp.Results, 2, "both sources contribute")
	// Ranked by seeders desc: Strong (80) before Weak (10).
	assert.Equal(t, "From Strong", resp.Results[0].Title)
	assert.Equal(t, "From Weak", resp.Results[1].Title)
	require.Len(t, resp.Sources, 2)
}

func TestSearchEndpointDisabledSourceSkipped(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	opt := func(c *Controller) {
		c.settings.SearchSources = &[]api.SearchSource{
			{ID: "off", Type: api.Jacred, Enabled: utils.Ptr(false), URL: utils.Ptr(srv.URL)},
		}
	}
	ctrl, cleanup := newTestController(t, opt)
	defer cleanup()

	rr := doGet(t, ctrl.router, "/api/v1/search?query=x")
	require.Equal(t, http.StatusOK, rr.Code)

	var resp api.SearchResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	assert.Empty(t, resp.Sources, "disabled source must not be queried")
	assert.False(t, called, "disabled source endpoint must not be hit")
}

func TestSearchEndpointNoSourcesConfigured(t *testing.T) {
	ctrl, cleanup := newTestController(t)
	defer cleanup()

	rr := doGet(t, ctrl.router, "/api/v1/search?query=anything")
	require.Equal(t, http.StatusOK, rr.Code)

	var resp api.SearchResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	assert.Empty(t, resp.Results)
	assert.Empty(t, resp.Sources)
}

func TestSearchEndpointMissingQuery(t *testing.T) {
	ctrl, cleanup := newTestController(t)
	defer cleanup()

	// query is required → request validation should reject it.
	rr := doGet(t, ctrl.router, "/api/v1/search")
	assert.Equal(t, http.StatusBadRequest, rr.Code)
}

func TestSearchSourceAPIKeyRedactedInGetSettings(t *testing.T) {
	ctrl, cleanup := newTestController(t, withSearchJacred("http://example", "super-secret"))
	defer cleanup()

	rr := doGet(t, ctrl.router, "/api/v1/settings")
	require.Equal(t, http.StatusOK, rr.Code)

	var settings api.Settings
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &settings))
	require.NotNil(t, settings.SearchSources)
	require.Len(t, *settings.SearchSources, 1)
	assert.Equal(t, secretRedactionMask, utils.Val((*settings.SearchSources)[0].APIKey))
}

func TestCardigannCredsRedactedAndPreserved(t *testing.T) {
	withCreds := func(c *Controller) {
		c.settings.SearchSources = &[]api.SearchSource{{
			ID: "kinozal", Type: api.Cardigann, Enabled: utils.Ptr(true),
			Username: utils.Ptr("kuser"), Password: utils.Ptr("kpass"),
		}}
	}
	ctrl, cleanup := newTestController(t, withCreds)
	defer cleanup()
	require.NoError(t, ctrl.db.UpdateSettings(ctrl.settings))

	// GET: password redacted, username shown.
	rr := doGet(t, ctrl.router, "/api/v1/settings")
	var got api.Settings
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &got))
	src := (*got.SearchSources)[0]
	assert.Equal(t, "kuser", utils.Val(src.Username), "username is not secret")
	assert.Equal(t, secretRedactionMask, utils.Val(src.Password), "password must be redacted")

	// PATCH back the redacted password → real password preserved.
	body := api.Settings{SearchSources: &[]api.SearchSource{{
		ID: "kinozal", Type: api.Cardigann, Enabled: utils.Ptr(true),
		Username: utils.Ptr("kuser"), Password: utils.Ptr(secretRedactionMask),
	}}}
	rr = testutil.NewRequest().Patch("/api/v1/settings").WithJsonBody(body).GoWithHTTPHandler(t, ctrl.router).Recorder
	require.Equal(t, http.StatusNoContent, rr.Code)

	stored, err := ctrl.db.GetSettings()
	require.NoError(t, err)
	assert.Equal(t, "kpass", utils.Val((*stored.SearchSources)[0].Password),
		"real password must survive a redacted round-trip")
}

func TestUpdateSettingsPreservesRedactedAPIKey(t *testing.T) {
	ctrl, cleanup := newTestController(t, withSearchJacred("http://example", "super-secret"))
	defer cleanup()
	// Persist the initial source so UpdateSettings can read the old key back.
	require.NoError(t, ctrl.db.UpdateSettings(ctrl.settings))

	// Simulate a settings-UI round-trip: read redacted, write it straight back.
	body := api.Settings{
		SearchSources: &[]api.SearchSource{
			{ID: "mock", Type: api.Jacred, Enabled: utils.Ptr(true), URL: utils.Ptr("http://example"), APIKey: utils.Ptr(secretRedactionMask)},
		},
	}
	rr := testutil.NewRequest().Patch("/api/v1/settings").WithJsonBody(body).GoWithHTTPHandler(t, ctrl.router).Recorder
	require.Equal(t, http.StatusNoContent, rr.Code)

	stored, err := ctrl.db.GetSettings()
	require.NoError(t, err)
	require.NotNil(t, stored.SearchSources)
	require.Len(t, *stored.SearchSources, 1)
	assert.Equal(t, "super-secret", utils.Val((*stored.SearchSources)[0].APIKey),
		"real API key must survive a redacted round-trip")
}

// Регрессия Кинозала (2026-07-08): маска НИКОГДА не должна оседать в хранилище
// как реальный секрет. Раньше при первом сохранении (нет прежнего источника с
// этим id) маска писалась как есть → логин навсегда ломался, отправляя
// "********" как пароль. Теперь такой секрет вычищается в пусто.
func TestUpdateSettingsNeverStoresMask(t *testing.T) {
	ctrl, cleanup := newTestController(t)
	defer cleanup()

	// Свежий источник, которого в старых настройках нет, приходит с маской в
	// пароле (например, фронт отправил подтянутое из redacted-GET значение).
	body := api.Settings{
		SearchSources: &[]api.SearchSource{
			{ID: "kinozal", Type: api.Cardigann, Enabled: utils.Ptr(true),
				Username: utils.Ptr("user1"), Password: utils.Ptr(secretRedactionMask)},
		},
	}
	rr := testutil.NewRequest().Patch("/api/v1/settings").WithJsonBody(body).GoWithHTTPHandler(t, ctrl.router).Recorder
	require.Equal(t, http.StatusNoContent, rr.Code)

	stored, err := ctrl.db.GetSettings()
	require.NoError(t, err)
	require.NotNil(t, stored.SearchSources)
	require.Len(t, *stored.SearchSources, 1)
	got := (*stored.SearchSources)[0]
	assert.Equal(t, "user1", utils.Val(got.Username), "логин сохраняется как есть")
	assert.NotEqual(t, secretRedactionMask, utils.Val(got.Password),
		"маска не должна попасть в хранилище как пароль")
	assert.Empty(t, utils.Val(got.Password),
		"без прежнего значения маска вычищается в пусто, а не остаётся '********'")
}

// unmaskSecret изолированно: маска → prev (или nil), любое другое → как есть.
func TestUnmaskSecret(t *testing.T) {
	real := "real-secret"
	require.Equal(t, "real-secret", utils.Val(unmaskSecret(utils.Ptr(secretRedactionMask), &real)),
		"маска восстанавливается прежним значением")
	require.Nil(t, unmaskSecret(utils.Ptr(secretRedactionMask), nil),
		"маска без прежнего значения → nil (не сохраняем '********')")
	require.Equal(t, "brand-new", utils.Val(unmaskSecret(utils.Ptr("brand-new"), &real)),
		"новое значение проходит как есть")
	require.Equal(t, "", utils.Val(unmaskSecret(utils.Ptr(""), &real)),
		"пустая строка (очистка) проходит как есть")
}
