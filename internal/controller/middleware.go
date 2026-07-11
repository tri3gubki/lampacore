// SPDX-FileCopyrightText: 2026 TorrPlay
// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/tri3gubki/palinkacore/internal/api"
	"github.com/tri3gubki/palinkacore/internal/auth"
	"github.com/tri3gubki/palinkacore/internal/utils"
)

func (c *Controller) NewAuthenticator() openapi3filter.AuthenticationFunc {
	return func(ctx context.Context, input *openapi3filter.AuthenticationInput) error {
		c.mu.RLock()
		settings := c.settings
		c.mu.RUnlock()

		if !utils.Val(settings.Auth.Enabled) {
			return nil
		}

		authType := utils.Val(settings.Auth.Type)
		username := utils.Val(settings.Auth.Username)
		password := utils.Val(settings.Auth.Password)

		if username == "" || password == "" {
			return errors.New("authentication not configured correctly")
		}

		var jwtSecret string
		if authType == api.Bearer {
			var err error
			jwtSecret, err = c.db.GetJWTSecret()
			if err != nil {
				return errors.New("authentication not configured correctly")
			}
			if jwtSecret == "" {
				return errors.New("authentication not configured correctly")
			}
		}

		switch input.SecuritySchemeName {
		case "basicAuth":
			if authType != api.Basic {
				return errors.New("basic authentication is not enabled")
			}
			authHeader := input.RequestValidationInput.Request.Header.Get("Authorization")
			if authHeader == "" {
				return &api.AuthError{Message: "authorization header is missing", Type: "Basic"}
			}
			user, pass, ok := input.RequestValidationInput.Request.BasicAuth()
			if !ok {
				return &api.AuthError{Message: "invalid basic auth format", Type: "Basic"}
			}
			if user != username || pass != password {
				return &api.AuthError{Message: "invalid credentials", Type: "Basic"}
			}
			return nil
		case "bearerAuth":
			if authType != api.Bearer {
				return errors.New("bearer authentication is not enabled")
			}
			authHeader := input.RequestValidationInput.Request.Header.Get("Authorization")
			if authHeader == "" {
				return &api.AuthError{Message: "authorization header is missing", Type: "Bearer"}
			}

			tokenString := strings.TrimPrefix(authHeader, "Bearer ")
			if _, err := auth.ValidateToken(tokenString, []byte(jwtSecret)); err != nil {
				return &api.AuthError{Message: fmt.Sprintf("invalid token: %v", err), Type: "Bearer"}
			}
			return nil
		case "cookieAuth":
			if authType != api.Bearer {
				return nil
			}
			cookie, err := input.RequestValidationInput.Request.Cookie("session")
			if err != nil {
				return &api.AuthError{Message: "missing session cookie", Type: "cookie"}
			}
			if _, err := auth.ValidateToken(cookie.Value, []byte(jwtSecret)); err != nil {
				return &api.AuthError{Message: fmt.Sprintf("invalid token: %v", err), Type: "cookie"}
			}
			return nil
		}

		return errors.New("authentication failed")
	}
}

func (c *Controller) SlogMiddleware() func(next http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c.mu.RLock()
			logger := c.logger
			c.mu.RUnlock()

			logAttrs := []any{
				slog.String("method", r.Method),
				slog.String("path", r.URL.Path),
			}
			// chi middleware.RequestID ставит request-ID в context — пробрасываем
			// в структурный лог для корреляции запроса с error-traces.
			if reqID := middleware.GetReqID(r.Context()); reqID != "" {
				logAttrs = append(logAttrs, slog.String("req_id", reqID))
			}
			if r.URL.RawQuery != "" {
				logAttrs = append(logAttrs, slog.String("query", r.URL.RawQuery))
			}
			logAttrs = append(logAttrs, slog.String("user-agent", r.UserAgent()))

			logger = logger.With(logAttrs...)

			ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
			t1 := time.Now()

			defer func() {
				logger.Debug("request completed",
					"status", ww.Status(),
					"duration", time.Since(t1),
				)
			}()

			next.ServeHTTP(ww, r)
		})
	}
}

func (c *Controller) MetricsMiddleware() func(next http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
			start := time.Now()

			defer func() {
				// Use chi.RouteContext to get the route pattern.
				routeCtx := chi.RouteContext(r.Context())
				path := routeCtx.RoutePattern()
				// Sometimes path is empty, for example for static files.
				// In that case, we can use r.URL.Path.
				if path == "" {
					path = r.URL.Path
				}

				duration := time.Since(start)
				statusCode := strconv.Itoa(ww.Status())
				method := r.Method

				c.metrics.HTTPRequestsTotal.WithLabelValues(statusCode, method, path).Inc()
				c.metrics.HTTPRequestDuration.WithLabelValues(statusCode, method, path).Observe(duration.Seconds())

				// r.ContentLength can be -1 if the size is unknown.
				if r.ContentLength > 0 {
					c.metrics.HTTPRequestSizeBytes.WithLabelValues(statusCode, method, path).Observe(float64(r.ContentLength))
				}

				c.metrics.HTTPResponseSizeBytes.WithLabelValues(statusCode, method, path).Observe(float64(ww.BytesWritten()))
			}()

			next.ServeHTTP(ww, r)
		})
	}
}
