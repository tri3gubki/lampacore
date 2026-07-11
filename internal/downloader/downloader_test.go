// SPDX-FileCopyrightText: 2026 TorrPlay
// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package downloader

import (
	"bytes"
	"crypto/rand"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tri3gubki/palinkacore/internal/api"
	"github.com/tri3gubki/palinkacore/internal/database"
	"github.com/tri3gubki/palinkacore/internal/metrics"
)

// MockDB is a mock implementation of the DatabaseInterface for testing.
type MockDB struct {
	database.DatabaseInterface
	torrents []*api.Torrent
	err      error
}

func (m *MockDB) GetTorrents() ([]*api.Torrent, error) {
	return m.torrents, m.err
}

func newTestTorrent(t *testing.T, name string, totalSize int64) *metainfo.MetaInfo {
	t.Helper()
	pieceLength := int64(16 * 1024)
	numPieces := (totalSize + pieceLength - 1) / pieceLength
	info := metainfo.Info{
		Name:        name,
		Length:      totalSize,
		PieceLength: pieceLength,
		Pieces:      make([]byte, 20*numPieces),
	}
	// Use random data for piece hashes to make it a valid torrent structure.
	_, err := rand.Read(info.Pieces)
	require.NoError(t, err)
	mi := &metainfo.MetaInfo{
		InfoBytes: mustEncodeInfo(t, &info),
	}
	return mi
}

func mustEncodeInfo(t *testing.T, info *metainfo.Info) []byte {
	t.Helper()
	var buf bytes.Buffer
	err := bencode.NewEncoder(&buf).Encode(info)
	require.NoError(t, err)
	return buf.Bytes()
}

func TestDownloader_ProcessTorrents_Metrics(t *testing.T) {
	// 1. Setup a test torrent.
	testMetaInfo := newTestTorrent(t, "test-torrent", 1024)
	testHash := testMetaInfo.HashInfoBytes()
	storageType := api.File
	testApiTorrent := &api.Torrent{
		Hash:    testHash,
		Magnet:  testMetaInfo.Magnet(nil, nil).String(),
		Storage: &storageType,
	}

	// 2. Setup mocks and test dependencies.
	td := t.TempDir()
	pc, err := storage.NewBoltPieceCompletion(filepath.Join(td, "pieces.db"))
	require.NoError(t, err)
	defer pc.Close()

	db := &MockDB{
		torrents: []*api.Torrent{testApiTorrent},
	}
	m := metrics.New()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	// Use a real torrent client, but configured to not touch the network.
	clientCfg := torrent.NewDefaultClientConfig()
	clientCfg.DataDir = td
	clientCfg.NoDHT = true
	clientCfg.DisablePEX = true
	clientCfg.DisableTrackers = true
	clientCfg.DisableWebtorrent = true
	clientCfg.DisableWebseeds = true
	client, err := torrent.NewClient(clientCfg)
	require.NoError(t, err)
	defer client.Close()

	// Create the downloader instance.
	downloader := New(client, db, logger, m, pc, td, nil)
	originalGotInfoTimeout := gotInfoTimeout
	gotInfoTimeout = 1 * time.Millisecond // Set a very short timeout for testing.
	defer func() {
		gotInfoTimeout = originalGotInfoTimeout
	}()

	// 3. Run the function to be tested.
	downloader.processTorrents()

	// 4. Assert the results.
	// Check that the metric was updated to 0, since we have one torrent that will fail to get info.
	require.Eventually(t, func() bool {
		return testutil.ToFloat64(m.DownloadingTorrents) == 0
	}, time.Second, 10*time.Millisecond, "DownloadingTorrents metric should be 0")

	// Verify that if we run it again, it's still 0 (not incremented).
	downloader.processTorrents()
	assert.Equal(t, float64(0), testutil.ToFloat64(m.DownloadingTorrents), "DownloadingTorrents metric should remain 0")

	// Now, let's simulate the torrent completing by having the DB return no torrents.
	db.torrents = []*api.Torrent{}
	downloader.processTorrents()
	require.Eventually(t, func() bool {
		return testutil.ToFloat64(m.DownloadingTorrents) == 0
	}, time.Second, 10*time.Millisecond, "DownloadingTorrents metric should be 0 after torrent is removed")
}

// TestPickHead покрывает выбор файла-головы последовательной загрузки (W7):
// активный файл — голова, после его докачки идёт следующий, переключение серии
// переставляет голову, паузы/докачанные пропускаются.
func TestPickHead(t *testing.T) {
	ptr := func(i int) *int { return &i }
	// skip-набор: индексы, которые «докачаны или на паузе».
	skipSet := func(idxs ...int) func(int) bool {
		m := map[int]bool{}
		for _, i := range idxs {
			m[i] = true
		}
		return func(i int) bool { return m[i] }
	}

	// video-набор: по умолчанию все файлы — видео (allVideo); videoSet задаёт явно.
	allVideo := func(int) bool { return true }
	videoSet := func(idxs ...int) func(int) bool {
		m := map[int]bool{}
		for _, i := range idxs {
			m[i] = true
		}
		return func(i int) bool { return m[i] }
	}

	tests := []struct {
		name     string
		n        int
		active   *int
		oneAhead bool
		skip     func(int) bool
		video    func(int) bool
		want     int
	}{
		// Постоянная загрузка (oneAhead=false): качаем всё последовательно.
		{"no active → first incomplete", 5, nil, false, skipSet(), allVideo, 0},
		{"no active, ep0 done → ep1", 5, nil, false, skipSet(0), allVideo, 1},
		{"active ep3 incomplete → ep3 (не ep0)", 5, ptr(3), false, skipSet(), allVideo, 3},
		{"active ep3 done → next ep4", 5, ptr(3), false, skipSet(3), allVideo, 4},
		{"active ep4 (последняя) done → добор с начала ep1", 5, ptr(4), false, skipSet(0, 4), allVideo, 1},
		{"active ep2 done, всё после докачано → с начала ep0", 5, ptr(2), false, skipSet(2, 3, 4), allVideo, 0},
		{"всё докачано → -1", 3, ptr(1), false, skipSet(0, 1, 2), allVideo, -1},
		{"active вне диапазона → как nil (ep0)", 5, ptr(99), false, skipSet(), allVideo, 0},
		{"переключение: смотрю ep1, ep0 ещё качается → голова ep1", 5, ptr(1), false, skipSet(), allVideo, 1},
		// Кэш-просмотр (oneAhead=true): активная + ОДНА следующая, дальше СТОП.
		{"кэш: смотрю ep2, ep2 качается → ep2", 8, ptr(2), true, skipSet(), allVideo, 2},
		{"кэш: ep2 докачан → одна следующая ep3", 8, ptr(2), true, skipSet(2), allVideo, 3},
		{"кэш: ep2 и ep3 докачаны → СТОП (-1, не ep4)", 8, ptr(2), true, skipSet(2, 3), allVideo, -1},
		{"кэш: последняя серия докачана → СТОП", 8, ptr(7), true, skipSet(7), allVideo, -1},
		{"кэш без active → -1 (только метаданные, ждём выбора серии)", 8, nil, true, skipSet(0, 1), allVideo, -1},
		{"кэш без active, ничего не докачано → -1 (не качаем до выбора)", 8, nil, true, skipSet(), allVideo, -1},
		// Регрессия AUDIT-2026-07-09 S2: пак с сабами МЕЖДУ сериями
		// [0]=ep1.mkv [1]=ep2.ass (prio 0 от watch-окна) [2]=ep2.mkv:
		// сырой a+1 давал -1 и гасил все приоритеты, включая ep2.mkv.
		{"кэш: ep1 докачан, следом саб на паузе → следующая СЕРИЯ ep2.mkv",
			3, ptr(0), true, skipSet(0, 1), videoSet(0, 2), 2},
		{"кэш: следующая серия за сабом тоже докачана → СТОП",
			3, ptr(0), true, skipSet(0, 1, 2), videoSet(0, 2), -1},
		{"кэш: хвост из одних сабов/дорожек после активной → СТОП",
			3, ptr(0), true, skipSet(0), videoSet(0), -1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, pickHead(tc.n, tc.active, tc.oneAhead, tc.skip, tc.video))
		})
	}
}
