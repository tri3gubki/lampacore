// SPDX-FileCopyrightText: 2026 TorrPlay
// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package controller

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/tri3gubki/palinkacore/internal/api"
	"github.com/tri3gubki/palinkacore/internal/auth"
	"github.com/tri3gubki/palinkacore/internal/buildinfo"
	"github.com/tri3gubki/palinkacore/internal/logging"
	"github.com/tri3gubki/palinkacore/internal/utils"
)

func (c *Controller) GetLogs(w http.ResponseWriter, _ *http.Request) {
	entries := logging.DefaultStore.Entries()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(entries); err != nil {
		api.HTTPError(w, err.Error(), http.StatusInternalServerError)
	}
}

func (c *Controller) GetMemoryStats(w http.ResponseWriter, _ *http.Request) {
	stats := c.storageClient.GetMemoryStats()

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(api.MemoryStats(stats)); err != nil {
		api.HTTPError(w, err.Error(), http.StatusInternalServerError)
	}
}

func (c *Controller) GetSystemInfo(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(api.SystemInfo{
		BuildDate: buildinfo.BuildDate,
		Commit:    buildinfo.Commit,
		Uptime:    int64(time.Since(c.startedAt).Seconds()),
		Version:   buildinfo.Version,
	}); err != nil {
		api.HTTPError(w, err.Error(), http.StatusInternalServerError)
	}
}

func (c *Controller) GetToken(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		api.HTTPError(w, "invalid form data", http.StatusBadRequest)
		return
	}

	grantType := r.FormValue("grant_type")
	username := r.FormValue("username")
	password := r.FormValue("password")

	if grantType != "password" {
		api.HTTPError(w, "unsupported grant_type", http.StatusBadRequest)
		return
	}

	c.mu.RLock()
	settings := c.settings
	c.mu.RUnlock()

	if settings.Auth == nil || !utils.Val(settings.Auth.Enabled) {
		api.HTTPError(w, "authentication not enabled", http.StatusServiceUnavailable)
		return
	}

	if utils.Val(settings.Auth.Username) != username || utils.Val(settings.Auth.Password) != password {
		api.HTTPError(w, "invalid credentials", http.StatusUnauthorized)
		return
	}

	if utils.Val(settings.Auth.Type) != "bearer" {
		api.HTTPError(w, "token endpoint not supported for basic auth", http.StatusBadRequest)
		return
	}

	jwtSecret, err := c.db.GetJWTSecret()
	if err != nil {
		api.HTTPError(w, "failed to get JWT secret", http.StatusInternalServerError)
		return
	}

	token, err := auth.GenerateToken(username, []byte(jwtSecret))
	if err != nil {
		api.HTTPError(w, "failed to generate token", http.StatusInternalServerError)
		return
	}

	cookie := http.Cookie{
		Name:     "session",
		Value:    token,
		Expires:  time.Now().Add(auth.TokenExpiry),
		HttpOnly: true,
		Path:     "/",
		SameSite: http.SameSiteLaxMode,
	}
	http.SetCookie(w, &cookie)

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(api.TokenResponse{
		AccessToken: token,
		TokenType:   "Bearer",
		ExpiresIn:   utils.Ptr(int(auth.TokenExpiry / time.Second)),
	}); err != nil {
		api.HTTPError(w, err.Error(), http.StatusInternalServerError)
	}
}
