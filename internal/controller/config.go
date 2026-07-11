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
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/tri3gubki/palinkacore/internal/api"
	"github.com/tri3gubki/palinkacore/internal/logging"
	memstorage "github.com/tri3gubki/palinkacore/pkg/storage"
	"gopkg.in/natefinch/lumberjack.v2"
)

func (c *Controller) configureTorrentClient(clientLevel slog.Level) error {
	c.mu.RLock()
	oldClient := c.client
	oldStorageClient := c.storageClient
	settings := c.settings
	logger := c.logger
	c.mu.RUnlock()

	// Build the new client/storage BEFORE tearing down the old one, so c.client
	// is never observed pointing at a closed client during a settings-triggered
	// reconfigure. (Both clients use ListenPort=0, so they get distinct ephemeral
	// ports and can coexist for the brief swap window — no port conflict, and the
	// old 500ms sleep workaround is no longer needed.)
	clientConfig := torrent.NewDefaultClientConfig()
	clientConfig.DisableIPv6 = *settings.DisableIpv6
	clientConfig.ExtendedHandshakeClientVersion = "qBittorrent/5.1.4"
	// НЕ требуем шифрованный handshake. RequirePreferred=true отбраковывал всех
	// пиров без header-obfuscation → на торренте с 933 сидерами подключалось лишь
	// ~40 (и падало) → скорость упиралась в ~битрейт 4K → лаги. Дефолт anacrolix
	// (Preferred=true, RequirePreferred=false): шифрование предпочитается, но
	// нешифрованные пиры ТОЖЕ подключаются → используем всех сидеров (как TorrServer).
	clientConfig.HeaderObfuscationPolicy.Preferred = true
	clientConfig.HeaderObfuscationPolicy.RequirePreferred = false
	clientConfig.ListenPort = 0
	// Сидируем завершённое всё время, пока торрент в клиенте (по умолчанию
	// anacrolix НЕ раздаёт после завершения): уважение к сообществу —
	// онлайн-кеш сидирует все 48ч жизни, загрузки — пока загружены.
	clientConfig.Seed = true
	clientConfig.Slogger = c.configureLogger(clientLevel)

	// Peer-connection limits raised above anacrolix defaults (50/25/100/500). The
	// default cap of 50 established conns/torrent left most peers unused on
	// well-seeded torrents (~100 seeders → only ~50 connected → slow 4K stream).
	// These are TorrServer-class streaming values: connect to far more seeders for
	// higher aggregate throughput. Modest socket/RAM cost for a homelab server.
	clientConfig.EstablishedConnsPerTorrent = 200
	clientConfig.HalfOpenConnsPerTorrent = 50
	clientConfig.TotalHalfOpenConns = 200
	clientConfig.TorrentPeersHighWater = 1000

	storageClient := memstorage.NewClient(*settings.MaxMemory, logger)
	// Синхронизируем anacrolix с фактом выселения кусков из memory-кеша.
	// Без этого его completion-bitmap продолжал считать выселенный кусок
	// complete: ридеры читали в пустоту (стопы при больших перемотках),
	// DownloadPieces/прелоад но-опился, а ?stat врал фронту о готовности —
	// «битый кеш» лечился только рестартом.
	storageClient.SetOnEvict(c.onPiecesEvicted)
	clientConfig.DefaultStorage = storageClient

	client, err := torrent.NewClient(clientConfig)
	if err != nil {
		return fmt.Errorf("failed to initiate torrent client: %w", err)
	}

	// Swap in the new client atomically, then close the old one. Closing AFTER
	// the swap means readers transition old(open) -> new(open), never -> closed.
	c.mu.Lock()
	c.client = client
	c.storageClient = storageClient
	c.mu.Unlock()

	if oldClient != nil {
		_ = oldClient.Close()
		<-oldClient.Closed()
	}
	if oldStorageClient != nil {
		_ = oldStorageClient.Close()
		<-oldStorageClient.Closed()
	}

	return nil
}

// onPiecesEvicted пробрасывает выселение кусков из memory-storage в anacrolix:
// Piece.UpdateCompletion переспрашивает Completion() у storage, чинит bitmap
// и приоритеты запросов. Вызывается storage-клиентом в отдельной горутине,
// без его внутренних блокировок.
func (c *Controller) onPiecesEvicted(evicted map[metainfo.Hash][]int) {
	c.mu.RLock()
	client := c.client
	c.mu.RUnlock()
	if client == nil {
		return
	}

	for ih, indices := range evicted {
		to, ok := client.Torrent(ih)
		if !ok || to.Info() == nil {
			continue
		}
		numPieces := to.NumPieces()
		for _, idx := range indices {
			if idx >= 0 && idx < numPieces {
				to.Piece(idx).UpdateCompletion()
			}
		}
	}
}

func (c *Controller) configureLogger(level slog.Level) *slog.Logger {
	var writer io.Writer = os.Stdout

	if _, isService := os.LookupEnv("PALINKACORE_RUNNING_AS_SERVICE"); isService {
		logFilePath := filepath.Join(c.dataDir, "palinkacore.log")
		lj := &lumberjack.Logger{
			Filename:   logFilePath,
			MaxSize:    5,
			MaxBackups: 3,
			MaxAge:     28,
			Compress:   true,
		}
		writer = lj
		c.logFile = lj
	}

	var handler slog.Handler

	slogOpts := &slog.HandlerOptions{Level: level}

	if level == slog.LevelDebug {
		slogOpts = &slog.HandlerOptions{
			AddSource: true,
			Level:     slog.LevelDebug,
		}
	}

	if *c.settings.LogFormat == api.JSON {
		handler = slog.NewJSONHandler(writer, slogOpts)
	} else {
		handler = slog.NewTextHandler(writer, slogOpts)
	}

	storeHandler := logging.NewStoreHandler(handler, logging.DefaultStore)

	return slog.New(storeHandler)
}

func (c *Controller) fetchTrackers() ([][]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	url := "https://raw.githubusercontent.com/ngosang/trackerslist/master/trackers_best_ip.txt"

	resp, err := c.httpClient.Get(ctx, url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP request failed with status: %s", resp.Status)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %w", err)
	}

	// Convert to string and and split by lines.
	content := string(body)
	lines := strings.Split(content, "\n")

	// Filter out empty lines and create a slice.
	var trackers []string
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			trackers = append(trackers, line)
		}
	}

	return [][]string{trackers}, nil
}
