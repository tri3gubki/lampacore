// SPDX-FileCopyrightText: 2026 TorrPlay
// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package controller

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"

	"github.com/tri3gubki/palinkacore/internal/api"
	"github.com/tri3gubki/palinkacore/internal/downloader"
	"github.com/tri3gubki/palinkacore/internal/indexers"
	"github.com/tri3gubki/palinkacore/internal/logging"
	"github.com/tri3gubki/palinkacore/internal/piececompletion"
	"github.com/tri3gubki/palinkacore/internal/utils"
)

func (c *Controller) GetSettings(w http.ResponseWriter, _ *http.Request) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	redactedSettings := *c.settings
	if c.settings.Auth != nil {
		redactedAuth := *c.settings.Auth
		if redactedAuth.Password != nil {
			redactedAuth.Password = utils.Ptr(secretRedactionMask)
		}
		redactedSettings.Auth = &redactedAuth
	}
	redactSecret(&redactedSettings.OmdbAPIKey)
	redactSecret(&redactedSettings.TraktClientID)
	if c.settings.SearchSources != nil {
		redactedSources := make([]api.SearchSource, len(*c.settings.SearchSources))
		for i, s := range *c.settings.SearchSources {
			redactSecret(&s.APIKey)
			redactSecret(&s.Password)
			redactSecret(&s.Cookie)
			redactedSources[i] = s
		}
		redactedSettings.SearchSources = &redactedSources
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(redactedSettings); err != nil {
		api.HTTPError(w, err.Error(), http.StatusInternalServerError)
	}
}

func (c *Controller) UpdateSettings(w http.ResponseWriter, r *http.Request) {
	var reqSettings api.Settings

	defer r.Body.Close()
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(&reqSettings); err != nil {
		api.HTTPError(w, fmt.Sprintf("invalid format for settings, %v", err), http.StatusBadRequest)
		return
	}

	var reconfigureLogger, reconfigureTorrentClient, restartHTTPServer, saveSettings bool

	c.mu.Lock()
	oldSettings, err := c.db.GetSettings()
	if err != nil {
		c.mu.Unlock()
		api.HTTPError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	newSettings := *oldSettings

	c.mu.Unlock()

	// Откатывать c.settings здесь больше НЕ нужно. Раньше широкий defer
	// делал c.settings = oldSettings на ЛЮБОЙ err != nil после этой точки,
	// включая failure в reconfigureLogger/configureTorrentClient/HTTP
	// restart - эти этапы идут УЖЕ ПОСЛЕ db.UpdateSettings. Результат:
	// DB содержала newSettings, в памяти - oldSettings. Раскол длился до
	// следующего рестарта.
	//
	// Теперь rollback inline и ровно в одном месте: при провале
	// db.UpdateSettings (см. ниже). До этой точки c.settings не мутируется,
	// после - DB-authoritative.

	if reqSettings.Auth != nil {
		var needsReplace bool
		authCopy := api.Auth{}
		if newSettings.Auth != nil {
			authCopy = *newSettings.Auth
		}

		if reqSettings.Auth.Enabled != nil {
			needsReplace = true
			authCopy.Enabled = reqSettings.Auth.Enabled
		}
		if reqSettings.Auth.Type != nil {
			needsReplace = true
			authCopy.Type = reqSettings.Auth.Type
		}
		if reqSettings.Auth.Username != nil {
			needsReplace = true
			authCopy.Username = reqSettings.Auth.Username
		}
		// Пароль, равный маске — round-trip GET→PATCH (UI прочитал «********»
		// и записал обратно): реальный пароль не трогаем — иначе маска молча
		// СТАНОВИЛАСЬ паролем (тот же механизм, что баг Кинозала 2026-07-08).
		if reqSettings.Auth.Password != nil && *reqSettings.Auth.Password != secretRedactionMask {
			needsReplace = true
			authCopy.Password = reqSettings.Auth.Password
		}
		if needsReplace {
			saveSettings = true
			newSettings.Auth = &authCopy
		}
	}

	if reqSettings.LogLevel != nil {
		newSettings.LogLevel = reqSettings.LogLevel
	}
	if reqSettings.LogFormat != nil {
		newSettings.LogFormat = reqSettings.LogFormat
	}
	if reqSettings.LogStoreSize != nil {
		newSettings.LogStoreSize = reqSettings.LogStoreSize
	}
	if reqSettings.MaxMemory != nil {
		newSettings.MaxMemory = reqSettings.MaxMemory
	}
	if reqSettings.DisableIpv6 != nil {
		newSettings.DisableIpv6 = reqSettings.DisableIpv6
	}
	if reqSettings.EnableDownloader != nil {
		newSettings.EnableDownloader = reqSettings.EnableDownloader
	}
	if reqSettings.HTTPServerPort != nil {
		newSettings.HTTPServerPort = reqSettings.HTTPServerPort
	}
	if reqSettings.FileStoragePath != nil {
		newSettings.FileStoragePath = reqSettings.FileStoragePath
	}
	if reqSettings.ReadaheadPercentage != nil {
		newSettings.ReadaheadPercentage = reqSettings.ReadaheadPercentage
	}
	if reqSettings.SearchSources != nil {
		// Arrays are replaced wholesale. Preserve real API keys for sources whose
		// incoming key is still the redaction mask (i.e. a settings UI round-trip
		// that read the redacted value and wrote it straight back).
		merged := preserveRedactedKeys(*reqSettings.SearchSources, oldSettings.SearchSources)
		newSettings.SearchSources = &merged
		saveSettings = true
	}
	// API-ключи метадата-сервисов (вводятся в UI, см. apikeys.go). Значение,
	// равное маске — это round-trip GET→PATCH: реальный ключ не трогаем.
	if reqSettings.OmdbAPIKey != nil && *reqSettings.OmdbAPIKey != secretRedactionMask {
		newSettings.OmdbAPIKey = reqSettings.OmdbAPIKey
	}
	if reqSettings.TraktClientID != nil && *reqSettings.TraktClientID != secretRedactionMask {
		newSettings.TraktClientID = reqSettings.TraktClientID
	}
	if reqSettings.OnboardingDone != nil {
		newSettings.OnboardingDone = reqSettings.OnboardingDone
	}

	// Perform validation on the merged settings.
	if newSettings.Auth != nil && utils.Val(newSettings.Auth.Enabled) {
		if utils.Val(newSettings.Auth.Type) == "" || utils.Val(newSettings.Auth.Username) == "" || utils.Val(newSettings.Auth.Password) == "" {
			api.HTTPError(w, "authentication type, username and password are required to enable authentication", http.StatusBadRequest)
			return
		}
		if utils.Val(newSettings.Auth.Type) == "bearer" {
			// Ensure JWT secret exists if bearer is enabled.
			if _, err := c.db.GetJWTSecret(); err != nil {
				api.HTTPError(w, "failed to get or create JWT secret", http.StatusInternalServerError)
				return
			}
		}
	}

	// Determine which components need reconfiguration.
	if utils.Differ(oldSettings.LogLevel, newSettings.LogLevel) {
		reconfigureLogger = true
		saveSettings = true
	}
	if utils.Differ(oldSettings.LogFormat, newSettings.LogFormat) {
		reconfigureLogger = true
		saveSettings = true
	}
	if utils.Differ(oldSettings.LogStoreSize, newSettings.LogStoreSize) {
		saveSettings = true
		logging.DefaultStore.Resize(*newSettings.LogStoreSize)
	}
	if utils.Differ(oldSettings.MaxMemory, newSettings.MaxMemory) {
		reconfigureTorrentClient = true
		saveSettings = true
	}
	if utils.Differ(oldSettings.DisableIpv6, newSettings.DisableIpv6) {
		reconfigureTorrentClient = true
		saveSettings = true
	}
	if utils.Differ(oldSettings.EnableDownloader, newSettings.EnableDownloader) {
		saveSettings = true
	}
	if utils.Differ(oldSettings.HTTPServerPort, newSettings.HTTPServerPort) {
		restartHTTPServer = true
		saveSettings = true
	}
	if utils.Differ(oldSettings.FileStoragePath, newSettings.FileStoragePath) {
		c.mu.Lock()
		if c.pieceCompletion != nil {
			c.pieceCompletion.Close()
			c.pieceCompletion = nil
		}

		if newSettings.FileStoragePath != nil && *newSettings.FileStoragePath != "" {
			p := *newSettings.FileStoragePath
			// Create the directory if it does not exist.
			if _, err := os.Stat(p); os.IsNotExist(err) {
				if err := os.MkdirAll(p, 0755); err != nil {
					c.mu.Unlock()
					api.HTTPError(w, fmt.Sprintf("failed to create file storage directory: %v", err), http.StatusBadRequest)
					return
				}
			}
			// Check for write permissions by creating a temporary file.
			tempFile, err := os.CreateTemp(p, "writable-test-")
			if err != nil {
				c.mu.Unlock()
				api.HTTPError(w, fmt.Sprintf("file storage path is not writable: %v", err), http.StatusBadRequest)
				return
			}
			_ = tempFile.Close()
			_ = os.Remove(tempFile.Name())

			// Create the new piece completion database.
			pc, err := piececompletion.New(p, c.logger)
			if err != nil {
				c.mu.Unlock()
				api.HTTPError(w, fmt.Sprintf("failed to create piece completion database: %v", err), http.StatusInternalServerError)
				return
			}
			c.pieceCompletion = pc
		}
		c.mu.Unlock()

		reconfigureTorrentClient = true
		// HTTP-сервер НЕ рестартуем: роутер/сервер от пути хранилища не
		// зависят (хендлеры читают c.settings/c.client через контроллер),
		// а рестарт рвал in-flight запросы на КАЖДОЕ сохранение хранилища —
		// BUGS №2. Ровно как ветки MaxMemory/DisableIpv6: только
		// reconfigureTorrentClient.
		saveSettings = true
	}
	if utils.Differ(oldSettings.ReadaheadPercentage, newSettings.ReadaheadPercentage) {
		saveSettings = true
	}
	if utils.Differ(oldSettings.OmdbAPIKey, newSettings.OmdbAPIKey) {
		saveSettings = true
	}
	if utils.Differ(oldSettings.OnboardingDone, newSettings.OnboardingDone) {
		saveSettings = true
	}
	if utils.Differ(oldSettings.TraktClientID, newSettings.TraktClientID) {
		saveSettings = true
		// Лента Главной подмешивает Trakt-сигналы — сбрасываем её кэш, чтобы
		// новый ключ заработал сразу, а не по истечении TTL старой ленты.
		invalidateHomeCache()
	}

	if saveSettings {
		c.mu.Lock()
		c.settings = &newSettings
		c.mu.Unlock()
		if err = c.db.UpdateSettings(&newSettings); err != nil {
			// БД-транзакция провалилась: откатываем in-memory к oldSettings,
			// иначе при следующем GET /settings отдали бы значения, которых
			// нет в БД (после рестарта они исчезнут).
			c.mu.Lock()
			c.settings = oldSettings
			c.mu.Unlock()
			api.HTTPError(w, fmt.Sprintf("failed to update settings, %v", err), http.StatusInternalServerError)
			return
		}
		// От этой точки DB-authoritative: post-save runtime-reconfig могут
		// упасть, но c.settings уже корректно соответствует БД.

		// Смена источников поиска (пароль/тумблер/URL) сбрасывает кэш выдачи:
		// иначе исправленный пароль Кинозала «не работал» ещё до 10 минут —
		// те же тайтлы отдавались из кэша старой (пустой) выдачи.
		if reqSettings.SearchSources != nil {
			indexers.FlushSearchCache()
		}
	}

	// Reconfigure components.
	if reconfigureLogger {
		reconfigureTorrentClient = true
		restartHTTPServer = true
		// Используем newSettings.LogLevel (локально вычисленный), а не
		// c.settings.LogLevel — последний читался без lock и зацепил race
		// detector. Семантически они эквивалентны на этом шаге (c.settings
		// тоже хранит обновлённое значение к моменту вызова), но локальное
		// чтение race-чистое.
		newLogger := c.configureLogger(*newSettings.LogLevel)
		c.mu.Lock()
		c.logger = newLogger
		c.mu.Unlock()
	}

	if reconfigureTorrentClient {
		if err = c.configureTorrentClient(slog.LevelError); err != nil {
			// Post-save: c.settings и БД уже = newSettings; torrent-client
			// reconfig провалился - логируем, но НЕ откатываем settings,
			// иначе раскол DB vs memory. Юзер увидит 500, и при ретрае
			// (или рестарте) клиент инициализируется по новым settings.
			c.logger.Error("torrent client reconfigure failed after settings save",
				"error", err)
			api.HTTPError(w, fmt.Sprintf("failed to reconfigure torrent client, %v", err), http.StatusInternalServerError)
			return
		}
		c.mu.Lock()
		if c.downloader != nil {
			c.downloader.Stop()
		}
		c.downloader = downloader.New(c.client, c.db, c.logger, c.metrics, c.pieceCompletion, utils.Val(newSettings.FileStoragePath), c.trackers)
		if *c.settings.EnableDownloader && *c.settings.FileStoragePath != "" {
			c.downloader.Start()
		}
		c.mu.Unlock()
	} else if utils.Differ(oldSettings.EnableDownloader, newSettings.EnableDownloader) {
		c.mu.Lock()
		if *c.settings.EnableDownloader && *c.settings.FileStoragePath != "" {
			c.downloader.Start()
		} else {
			c.downloader.Stop()
		}
		c.mu.Unlock()
	}

	if restartHTTPServer {
		go func() {
			// Build the new router outside of any locks.
			newRouter := c.buildRouter()

			c.mu.Lock()
			// Atomically swap the router and update the server address.
			c.router = newRouter
			addr := net.JoinHostPort(c.httpAddr, strconv.Itoa(c.resolveHTTPPort()))
			c.httpServer.SetAddr(addr)
			c.mu.Unlock()

			// Set the new router on the HTTP server and restart it.
			c.httpServer.SetRouter(newRouter)

			if err := c.httpServer.Restart(); err != nil {
				c.logger.Debug(fmt.Sprintf("failed to update settings, %v", err))
			}
		}()
	}

	w.WriteHeader(http.StatusNoContent)
}
