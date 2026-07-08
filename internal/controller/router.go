// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package controller

import (
	"fmt"
	"log/slog"
	"net/http"
	"path"
	"strings"

	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/cors"
	nethttpmiddleware "github.com/oapi-codegen/nethttp-middleware"
	"github.com/tri3gubki/palinkacore/internal/api"
	"github.com/tri3gubki/palinkacore/web"
)

// stripLCPrefixMiddleware removes a leading "/lc" path segment. The web nginx
// proxies <origin>/lc/* → here, forwarding the ORIGINAL encoded $request_uri so
// paths with spaces/brackets (e.g. "Euphoria S03 [DUB] [Dragon Money Studio]")
// survive intact. (The previous nginx rewrite + variable proxy_pass decoded the
// URI and re-sent it mangled → /files listings 404'd for such names.) We strip
// the /lc prefix here instead of in nginx. Backward-compatible: requests without
// /lc (direct, or nginx that already stripped) pass through untouched. Strips
// BOTH Path (decoded) and RawPath (encoded) so chi routing stays consistent.
func stripLCPrefixMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/lc" || strings.HasPrefix(r.URL.Path, "/lc/") {
			r.URL.Path = strings.TrimPrefix(r.URL.Path, "/lc")
			if r.URL.Path == "" {
				r.URL.Path = "/"
			}
			if r.URL.RawPath != "" {
				r.URL.RawPath = strings.TrimPrefix(r.URL.RawPath, "/lc")
				if r.URL.RawPath == "" {
					r.URL.RawPath = "/"
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (c *Controller) buildRouter() *chi.Mux {
	swagger, err := api.GetSwagger()
	if err != nil {
		panic(fmt.Sprintf("failed to load swagger spec: %v", err))
	}
	swagger.Servers = nil

	router := chi.NewRouter()
	router.Use(stripLCPrefixMiddleware)
	router.Use(c.SlogMiddleware())
	router.Use(c.MetricsMiddleware())
	router.Use(middleware.RealIP)
	router.Use(middleware.RequestID)
	router.Use(middleware.Recoverer)

	// CORS setup.
	corsMiddleware := cors.New(cors.Options{
		AllowedOrigins: []string{"*"},
		AllowedMethods: []string{"GET", "POST", "PUT", "PATCH", "DELETE", "OPTIONS", "HEAD"},
		AllowedHeaders: []string{
			"Accept", "Accept-Ranges", "Accept-Language", "Access-Control-Request-Private-Network",
			"Authorization", "Content-Language", "Content-Type", "Content-Length", "Origin", "Range",
		},
		ExposedHeaders:   []string{"Content-Range"},
		AllowCredentials: true,
		MaxAge:           600,
	})
	router.Use(corsMiddleware.Handler)
	router.Use(tSCorrectionMiddleware)

	if *c.settings.LogLevel == slog.LevelDebug {
		router.Mount("/debug", middleware.Profiler())
	}

	// Posters routes. Palinka uploads posters on every torrent add and serves them
	// back from here, so this stays.
	postersHandler := http.StripPrefix(c.postersPath, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, "/")
		ext := path.Ext(p)
		r.URL.Path = strings.TrimSuffix(p, ext)
		c.images.ServeHTTP(w, r)
	}))
	router.Mount(c.postersPath, postersHandler)

	// qBittorrent-compatible control endpoints + download file server, used by
	// Palinka's "Downloads" page. Registered directly (form-encoded / streaming —
	// not OpenAPI-validated). The JSON-spec'd /api/v2/torrents/add stays in the
	// generated handler group below.
	c.registerQBittorrentRoutes(router)
	c.registerFilesRoutes(router)
	c.registerFSRoutes(router)
	c.registerVerifyRoutes(router)
	c.registerHistoryRoutes(router)
	c.registerStateRoutes(router)
	c.registerTMDBProxyRoutes(router)
	c.registerDownloadsMetaRoutes(router)
	c.registerLibraryRoutes(router)
	c.registerHLSRoutes(router)
	c.registerRatingsRoutes(router)
	c.registerHomeRoutes(router)
	c.registerCardRoutes(router)
	c.registerEventRoutes(router)

	// API routes with middleware.
	router.Route("/", func(r chi.Router) {
		r.Use(
			nethttpmiddleware.OapiRequestValidatorWithOptions(
				swagger, &nethttpmiddleware.Options{
					Options: openapi3filter.Options{
						AuthenticationFunc: c.NewAuthenticator(),
					},
					ErrorHandlerWithOpts: c.ErrorHandler,
				},
			),
		)
		api.HandlerFromMux(c, r)
	})

	// Palinka-фронт раздаётся отдельным контейнером; здесь — только placeholder index.html
	// и любые HTML/SVG, что положим в web/static (например, будущая простая админка).
	router.Get("/", web.ServeStatic())
	router.Get("/{file:.*\\.(html|md|png|svg|txt|css|js)}", web.ServeStatic())

	return router
}

// SetupRouter initializes the router. It is idempotent and thread-safe.
func (c *Controller) SetupRouter() *chi.Mux {
	c.mu.RLock()
	if c.router != nil {
		c.mu.RUnlock()
		return c.router
	}
	c.mu.RUnlock()

	c.mu.Lock()
	defer c.mu.Unlock()

	// After acquiring the write lock, we must check again in case another
	// goroutine initialized the router while we were waiting for the lock.
	if c.router != nil {
		return c.router
	}

	c.router = c.buildRouter()
	return c.router
}
