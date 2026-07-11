// SPDX-FileCopyrightText: 2026 TorrPlay
// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package controller

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/go-chi/chi/v5"
	"github.com/tri3gubki/palinkacore/internal/api"
	"github.com/tri3gubki/palinkacore/internal/buildinfo"
	"github.com/tri3gubki/palinkacore/internal/database"
	"github.com/tri3gubki/palinkacore/internal/downloader"
	"github.com/tri3gubki/palinkacore/internal/httpclient"
	"github.com/tri3gubki/palinkacore/internal/httpserver"
	"github.com/tri3gubki/palinkacore/internal/images"
	"github.com/tri3gubki/palinkacore/internal/logging"
	"github.com/tri3gubki/palinkacore/internal/metrics"
	"github.com/tri3gubki/palinkacore/internal/piececompletion"
	"github.com/tri3gubki/palinkacore/internal/utils"
	memstorage "github.com/tri3gubki/palinkacore/pkg/storage"
)

const (
	fileStorageReadahead = 50 * 1024 * 1024 // 50MB
	// maxStreamReadahead ограничивает упреждение ридера для memory-стрима. Иначе
	// readahead = MaxMemory*ReadaheadPercentage/100 (при 1ГБ/90% = ~900МБ), и
	// несколько ридеров (seek + зависшие CLOSE-WAIT) с окнами по 900МБ размазывали
	// полосу → активное чтение голодало на не-кэшированных участках. Узкое окно
	// концентрирует загрузку на ближайших кусках (быстрый TTFB на seek); кэш
	// (MaxMemory) остаётся большим для истории/seek-back.
	maxStreamReadahead = 128 * 1024 * 1024 // 128MB
	// minStreamReadahead — пол упреждения memory-стрима: при малом MaxMemory
	// формула MaxMemory*ReadaheadPercentage/100 давала бы ~0 → каждый Read
	// ждал бы свой кусок по запросу, без опережающей закачки.
	minStreamReadahead = 16 * 1024 * 1024 // 16MB
	// a threshold to prevent the "viewed" timestamp for a file from being updated too frequently.
	fileViewedUpdateThreshold = 5 * time.Minute
	gotInfoTimeoutMsg         = "timeout waiting for torrent metadata"
	imageDownloadTimeout      = 1 * time.Minute
	// maxJSONBodyBytes ограничивает размер JSON-тел для /torrents, /settings,
	// PATCH /torrents/{hash}. Реальные payload — десятки байт; 1MB с запасом
	// и одновременно режет DoS-вектор «миллион nested-объектов через decode».
	maxJSONBodyBytes       = 1 << 20
	multipartFormMaxMemory = 1 << 20
	// maxTorrentPieces — верхняя граница для allocation в GetTorrentStats.
	// Защита от crafted-торрента с миллионами piece (каждый 16 байт в slice).
	// 100k piece × 4MB piece size = 400 GB torrent — потолок достаточный.
	maxTorrentPieces      = 100_000
	posterCleanupInterval = 6 * time.Hour
	torrentTrackerTTL     = 3 * time.Hour
)

var gotInfoTimeout = 30 * time.Second

// contentDispositionFilenameRe — компилируем один раз. Раньше пере-
// компилировался на каждый AddTorrent POST с Content-Disposition.
var contentDispositionFilenameRe = regexp.MustCompile(`filename="([^"]+)"`)

var _ api.ServerInterface = (*Controller)(nil)

// torrentTracker tracks loaded torrents and drops those that have been inactive for a specified time-to-live (TTL).
// This prevents the system from being overloaded with unused torrents and automatically frees up their associated memory.
type torrentTracker struct {
	cleanupDone   chan struct{}
	cleanupTicker *time.Ticker
	mu            sync.RWMutex
	torrents      map[metainfo.Hash]time.Time
	ttl           time.Duration
}

type Controller struct {
	client          *torrent.Client
	dataDir         string
	db              database.DatabaseInterface
	downloader      *downloader.Downloader
	httpAddr        string
	httpClient      *httpclient.Client
	httpServer      *httpserver.Server
	images          images.ServiceInterface
	logFile         io.Closer
	logger          *slog.Logger
	metrics         *metrics.Metrics
	mu              sync.RWMutex
	port            int
	pieceCompletion piececompletion.DeletablePieceCompletion
	// providerCache — живые поисковые провайдеры по sourceID: cardigann-сессия
	// (cookie jar, loginVerifyTTL) переживает запросы и НЕ логинится в трекер
	// на каждый некэшированный поиск. Пересоздание — по несовпадению
	// fingerprint конфига (см. buildAggregator). Значения — providerCacheEntry.
	providerCache sync.Map
	// activeStreams — живые стрим-ридеры по хешу (metainfo.Hash → *int32):
	// janitor/eviction не трогают торрент под зрителем (streams_active.go).
	activeStreams       sync.Map
	posterCleanupDone   chan struct{}
	posterCleanupTicker *time.Ticker
	posterOpMu          sync.Mutex
	// posterUpdatesWG отслеживает в-полёте poster-download goroutines,
	// чтобы Shutdown мог их дождаться (или отменить через shutdownCtx).
	posterUpdatesWG sync.WaitGroup
	postersPath     string
	router          *chi.Mux
	settings        *api.Settings
	// shutdownCtx сигнализирует фоновым горутинам что Shutdown инициирован.
	// handlePosterUpdate использует его как parent для своего timeout-context.
	shutdownCtx    context.Context
	shutdownCancel context.CancelFunc
	shutdownOnce   sync.Once
	startedAt      time.Time
	storageClient  *memstorage.Client
	torrentTracker torrentTracker
	trackers       [][]string

	api.Unimplemented
}

func NewController(dataDir string, ipAddr string, port int, dbClient database.DatabaseInterface, images images.ServiceInterface, metrics *metrics.Metrics) (*Controller, error) {
	settings, err := dbClient.GetSettings()
	if err != nil {
		return nil, err
	}

	logging.DefaultStore.Resize(utils.Val(settings.LogStoreSize))

	shutdownCtx, shutdownCancel := context.WithCancel(context.Background())
	c := &Controller{
		dataDir:           dataDir,
		db:                dbClient,
		images:            images,
		httpAddr:          ipAddr,
		httpClient:        httpclient.New(),
		metrics:           metrics,
		port:              port,
		posterCleanupDone: make(chan struct{}),
		postersPath:       "/posters/",
		settings:          settings,
		shutdownCtx:       shutdownCtx,
		shutdownCancel:    shutdownCancel,
		startedAt:         time.Now(),
		torrentTracker: torrentTracker{
			cleanupDone: make(chan struct{}),
			torrents:    make(map[metainfo.Hash]time.Time),
			ttl:         torrentTrackerTTL,
		},
	}

	c.logger = c.configureLogger(*settings.LogLevel)

	// Файловое хранилище: недоступный путь — НЕ фатальная ошибка. С дефолтом
	// «из коробки» /downloads (BUGS №1) путь гарантированно есть в контейнере
	// (VOLUME), но на голом хосте (dev на Mac, кастомный запуск) корень может
	// быть read-only — тогда деградируем в memory-режим с внятным warn,
	// а не валим весь сервис на старте.
	var pc piececompletion.DeletablePieceCompletion
	if fsp := utils.Val(settings.FileStoragePath); fsp != "" {
		storageErr := func() error {
			if _, err := os.Stat(fsp); os.IsNotExist(err) {
				if err := os.MkdirAll(fsp, 0755); err != nil {
					return fmt.Errorf("create file storage directory: %w", err)
				}
			}
			var err error
			pc, err = piececompletion.New(fsp, c.logger)
			if err != nil {
				return fmt.Errorf("create piece completion database: %w", err)
			}
			return nil
		}()
		if storageErr != nil {
			c.logger.Warn("file storage unavailable — falling back to memory-only mode (downloads disabled)",
				"path", fsp, "error", storageErr)
			pc = nil
			empty := ""
			settings.FileStoragePath = &empty
		}
	}
	c.pieceCompletion = pc

	// Check for auth override environment variable. This allows a user to regain
	// access to their settings if they have forgotten their credentials.
	if authOverride, exists := os.LookupEnv("PALINKACORE_DISABLE_AUTH"); exists {
		if enabled, err := strconv.ParseBool(authOverride); err == nil && enabled {
			if c.settings.Auth == nil {
				c.settings.Auth = &api.Auth{}
			}
			c.settings.Auth.Enabled = utils.Ptr(false)
			c.logger.Warn("Authentication has been disabled via the PALINKACORE_DISABLE_AUTH environment variable.")
		}
	}

	c.logger.Info(fmt.Sprintf("initializing PalinkaCore with data directory: %s", c.dataDir))

	// Доп-трекеры: live-список (ngosang) + вшитый fallback (гарантирует непустой
	// набор даже при провале фетча на старте). Периодически обновляется и
	// дотягивается к живым торрентам (startTrackerRefresh, см. trackers.go).
	c.trackers = c.buildTrackers()

	err = c.configureTorrentClient(slog.LevelError)
	if err != nil {
		return nil, err
	}

	c.downloader = downloader.New(c.client, c.db, c.logger, c.metrics, c.pieceCompletion, utils.Val(c.settings.FileStoragePath), c.trackers)

	if *settings.EnableDownloader {
		c.downloader.Start()
	}

	go c.startTorrentCleanup()
	go c.startPosterCleanup()
	go c.startTrackerRefresh()

	return c, nil
}

func (c *Controller) Start() {
	c.logger.Info("starting PalinkaCore...")
	c.logger.Info("build info", "commit", buildinfo.Commit, "version", buildinfo.Version, "build date", buildinfo.BuildDate)

	addr := net.JoinHostPort(c.httpAddr, strconv.Itoa(c.resolveHTTPPort()))
	c.httpServer = httpserver.NewServer(c.SetupRouter(), addr, c.logger)

	go func() {
		if err := c.httpServer.Run(); err != nil {
			c.logger.Error("HTTP server stopped with error", "error", err)
		}
	}()
}

func (c *Controller) Shutdown() {
	// Guard against a double Shutdown — closing the cleanup channels twice would
	// panic. sync.Once makes Shutdown idempotent.
	c.shutdownOnce.Do(func() {
		c.logger.Info("shutting down PalinkaCore...")

		// Сигнализируем in-flight handlePosterUpdate (и любым другим
		// горутинам, которые читают shutdownCtx) что пора заканчивать.
		if c.shutdownCancel != nil {
			c.shutdownCancel()
		}

		if c.httpServer != nil {
			_ = c.httpServer.Shutdown()
		}

		if c.downloader != nil {
			c.downloader.Stop()
		}

		close(c.torrentTracker.cleanupDone)
		close(c.posterCleanupDone)

		// Ждём poster-update goroutines до 5 секунд. Они почти всегда уже
		// отменились через shutdownCtx, но дать им шанс корректно записать
		// DB безопаснее, чем aborted-writes в дороге.
		waitDone := make(chan struct{})
		go func() { c.posterUpdatesWG.Wait(); close(waitDone) }()
		select {
		case <-waitDone:
		case <-time.After(5 * time.Second):
			c.logger.Warn("timed out waiting for poster updates to drain")
		}

		// Логируем close-ошибки на warn — раньше silently отбрасывались, и в
		// случае повреждения tom'а / file descriptor mismatch'а debug был
		// невозможен. На shutdown-path всё equally идёт под defer/sync.Once,
		// так что лишний лог-line не страшен.
		if err := c.storageClient.Close(); err != nil {
			c.logger.Warn("storage client close error", "error", err)
		}
		if c.pieceCompletion != nil {
			if err := c.pieceCompletion.Close(); err != nil {
				c.logger.Warn("piece completion close error", "error", err)
			}
		}
		// c.client.Close возвращает chan (не error) — оставляем как есть.
		_ = c.client.Close()
		if c.logFile != nil {
			if err := c.logFile.Close(); err != nil {
				c.logger.Warn("log file close error", "error", err)
			}
		}

		c.logger.Info("PalinkaCore stopped")
	})
}

// resolveHTTPPort determines the definitive port for the HTTP server by selecting between two possible sources.
// It gives precedence to the port number provided at application startup
// over the port number stored in the application's persistent settings.
func (c *Controller) resolveHTTPPort() int {
	if c.port < 1 || c.port > 65535 {
		return *c.settings.HTTPServerPort
	}

	return c.port
}
