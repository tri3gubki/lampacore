// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package controller

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/oapi-codegen/testutil"
	"github.com/stretchr/testify/require"
	"github.com/tri3gubki/palinkacore/internal/api"
	"github.com/tri3gubki/palinkacore/internal/utils"
)

func basicAuthHeader(user, pass string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
}

// Регрессия AUDIT-2026-07-09 I3: /echo обязан отвечать БЕЗ кредов даже при
// включённой авторизации — иначе docker-healthcheck (wget /echo) ловит 401,
// контейнер unhealthy, и palinka-web не стартует (depends_on service_healthy).
func TestEchoBypassesAuth(t *testing.T) {
	ctrl, cleanup := newTestController(t)
	defer cleanup()

	patch := api.Settings{Auth: &api.Auth{
		Enabled:  utils.Ptr(true),
		Type:     utils.Ptr(api.Basic),
		Username: utils.Ptr("u"),
		Password: utils.Ptr("p"),
	}}
	rr := testutil.NewRequest().Patch("/api/v1/settings").WithJsonBody(patch).GoWithHTTPHandler(t, ctrl.router).Recorder
	require.Equal(t, http.StatusNoContent, rr.Code)

	rr = testutil.NewRequest().Get("/echo").GoWithHTTPHandler(t, ctrl.router).Recorder
	require.Equal(t, http.StatusOK, rr.Code, "healthcheck без кредов должен работать при включённом auth")
}

// Регрессия AUDIT-2026-07-09 P4: round-trip GET→PATCH настроек Auth не должен
// сохранять маску «********» как реальный пароль — тот же механизм, что баг
// «Кинозал недели слал маску вместо пароля» (2026-07-08), но для basic-auth.
func TestAuthPasswordMaskRoundTrip(t *testing.T) {
	ctrl, cleanup := newTestController(t)
	defer cleanup()

	// UI включает авторизацию с реальным паролем.
	patch := api.Settings{Auth: &api.Auth{
		Enabled:  utils.Ptr(true),
		Type:     utils.Ptr(api.Basic),
		Username: utils.Ptr("user"),
		Password: utils.Ptr("real-password"),
	}}
	rr := testutil.NewRequest().Patch("/api/v1/settings").WithJsonBody(patch).GoWithHTTPHandler(t, ctrl.router).Recorder
	require.Equal(t, http.StatusNoContent, rr.Code)

	// GET маскирует пароль.
	req := testutil.NewRequest().Get("/api/v1/settings").WithHeader("Authorization", basicAuthHeader("user", "real-password"))
	rr = req.GoWithHTTPHandler(t, ctrl.router).Recorder
	require.Equal(t, http.StatusOK, rr.Code)
	var got api.Settings
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &got))
	require.NotNil(t, got.Auth)
	require.Equal(t, secretRedactionMask, utils.Val(got.Auth.Password))

	// Round-trip: UI пишет весь Auth-объект назад с маской — пароль цел.
	rr = testutil.NewRequest().Patch("/api/v1/settings").WithJsonBody(api.Settings{Auth: got.Auth}).
		WithHeader("Authorization", basicAuthHeader("user", "real-password")).
		GoWithHTTPHandler(t, ctrl.router).Recorder
	require.Equal(t, http.StatusNoContent, rr.Code)

	fromDB, err := ctrl.db.GetSettings()
	require.NoError(t, err)
	require.Equal(t, "real-password", utils.Val(fromDB.Auth.Password))

	// Настоящая смена пароля по-прежнему работает.
	rr = testutil.NewRequest().Patch("/api/v1/settings").WithJsonBody(api.Settings{Auth: &api.Auth{Password: utils.Ptr("new-password")}}).
		WithHeader("Authorization", basicAuthHeader("user", "real-password")).
		GoWithHTTPHandler(t, ctrl.router).Recorder
	require.Equal(t, http.StatusNoContent, rr.Code)

	fromDB, err = ctrl.db.GetSettings()
	require.NoError(t, err)
	require.Equal(t, "new-password", utils.Val(fromDB.Auth.Password))
}
