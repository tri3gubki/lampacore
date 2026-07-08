// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tri3gubki/palinkacore/internal/api"
	"github.com/tri3gubki/palinkacore/internal/utils"
)

func doPostForm(t *testing.T, router http.Handler, path string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	return rr
}

func seedFileTorrent(t *testing.T, ctrl *Controller) metainfo.Hash {
	t.Helper()
	ih := metainfo.NewHashFromHex("08ada5a7a6183aae1e09d831df6748d566095a10")
	tor := &api.Torrent{
		Hash:      ih,
		Magnet:    "magnet:?xt=urn:btih:08ada5a7a6183aae1e09d831df6748d566095a10",
		Name:      "Sintel",
		Storage:   utils.Ptr(api.File),
		TotalSize: 3000,
		Files: []api.TorrentFile{
			{Name: "a.mkv", Path: "Sintel/a.mkv", Length: 1000},
			{Name: "b.mkv", Path: "Sintel/b.mkv", Length: 2000},
		},
	}
	require.NoError(t, ctrl.db.CreateTorrent(tor))
	return ih
}

func TestQBitAppVersion(t *testing.T) {
	ctrl, cleanup := newTestController(t)
	defer cleanup()

	rr := doGet(t, ctrl.router, "/api/v2/app/version")
	require.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, qbitVersion, rr.Body.String())
}

func TestQBitTorrentsInfo(t *testing.T) {
	ctrl, cleanup := newTestController(t)
	defer cleanup()
	ih := seedFileTorrent(t, ctrl)

	rr := doGet(t, ctrl.router, "/api/v2/torrents/info")
	require.Equal(t, http.StatusOK, rr.Code)

	var infos []map[string]any
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &infos))
	require.Len(t, infos, 1)
	assert.Equal(t, ih.HexString(), infos[0]["hash"])
	assert.Equal(t, "Sintel", infos[0]["name"])
	assert.Equal(t, "/downloads/Sintel", infos[0]["content_path"])
	assert.Equal(t, float64(3000), infos[0]["size"])
	assert.Equal(t, "downloading", infos[0]["state"])
}

func TestQBitTorrentsFiles(t *testing.T) {
	ctrl, cleanup := newTestController(t)
	defer cleanup()
	ih := seedFileTorrent(t, ctrl)

	rr := doGet(t, ctrl.router, "/api/v2/torrents/files?hash="+ih.HexString())
	require.Equal(t, http.StatusOK, rr.Code)

	var files []map[string]any
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &files))
	require.Len(t, files, 2)
	assert.Equal(t, "Sintel/a.mkv", files[0]["name"])
	assert.Equal(t, float64(0), files[0]["index"])
	assert.Equal(t, float64(1), files[0]["priority"]) // default normal
}

func TestQBitStartStop(t *testing.T) {
	ctrl, cleanup := newTestController(t)
	defer cleanup()
	ih := seedFileTorrent(t, ctrl)

	// Stop → paused.
	rr := doPostForm(t, ctrl.router, "/api/v2/torrents/stop", url.Values{"hashes": {ih.HexString()}})
	require.Equal(t, http.StatusOK, rr.Code)

	stored, err := ctrl.db.GetTorrent(ih)
	require.NoError(t, err)
	assert.True(t, utils.Val(stored.Paused), "should be paused after stop")

	rr = doGet(t, ctrl.router, "/api/v2/torrents/info")
	var infos []map[string]any
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &infos))
	assert.Equal(t, "pausedDL", infos[0]["state"])

	// Start → resumed.
	rr = doPostForm(t, ctrl.router, "/api/v2/torrents/start", url.Values{"hashes": {ih.HexString()}})
	require.Equal(t, http.StatusOK, rr.Code)
	stored, err = ctrl.db.GetTorrent(ih)
	require.NoError(t, err)
	assert.False(t, utils.Val(stored.Paused), "should be resumed after start")
}

func TestQBitFilePrio(t *testing.T) {
	ctrl, cleanup := newTestController(t)
	defer cleanup()
	ih := seedFileTorrent(t, ctrl)

	rr := doPostForm(t, ctrl.router, "/api/v2/torrents/filePrio", url.Values{
		"hash":     {ih.HexString()},
		"id":       {"1"},
		"priority": {"0"},
	})
	require.Equal(t, http.StatusOK, rr.Code)

	stored, err := ctrl.db.GetTorrent(ih)
	require.NoError(t, err)
	require.NotNil(t, stored.Files[1].Priority)
	assert.Equal(t, 0, *stored.Files[1].Priority)
	assert.Nil(t, stored.Files[0].Priority, "untouched file keeps default")
}

func TestQBitDelete(t *testing.T) {
	ctrl, cleanup := newTestController(t)
	defer cleanup()
	ih := seedFileTorrent(t, ctrl)

	rr := doPostForm(t, ctrl.router, "/api/v2/torrents/delete", url.Values{
		"hashes":      {ih.HexString()},
		"deleteFiles": {"true"},
	})
	require.Equal(t, http.StatusOK, rr.Code)

	_, err := ctrl.db.GetTorrent(ih)
	assert.Error(t, err, "torrent should be gone from DB")
}

func TestQBitInfoOnlyFileStorage(t *testing.T) {
	ctrl, cleanup := newTestController(t)
	defer cleanup()

	// A memory-storage torrent must NOT appear in qBit info (it's a stream).
	ih := metainfo.NewHashFromHex("dd8255ecdc7ca55fb0bbf81323d87062db1f6d1c")
	require.NoError(t, ctrl.db.CreateTorrent(&api.Torrent{
		Hash: ih, Magnet: "magnet:?xt=urn:btih:dd8255ecdc7ca55fb0bbf81323d87062db1f6d1c",
		Name: "Mem", Storage: utils.Ptr(api.Memory), Files: []api.TorrentFile{},
	}))

	rr := doGet(t, ctrl.router, "/api/v2/torrents/info")
	var infos []map[string]any
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &infos))
	assert.Empty(t, infos, "memory torrents are not downloads")
}
