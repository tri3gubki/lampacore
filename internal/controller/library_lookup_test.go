// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tri3gubki/palinkacore/internal/api"
	"github.com/tri3gubki/palinkacore/internal/utils"
)

// Регрессия AUDIT-2026-07-09 F4: lookup обязан отдавать ext_audio — иначе
// local-first пути (повторный просмотр скачанного) играли ext-аниме мимо
// /hls-склейки, без русской дорожки.
func TestLibraryLookupExtAudio(t *testing.T) {
	ctrl, cleanup := newTestController(t)
	defer cleanup()

	ih := metainfo.NewHashFromHex("c9e15763f722f23e98a29decdfae341b98d53056")
	require.NoError(t, ctrl.db.CreateTorrent(&api.Torrent{
		Hash:    ih,
		Magnet:  samples[ih],
		Name:    "Anime S02",
		Storage: utils.Ptr(api.File),
		Files: []api.TorrentFile{
			// ep1: внешний дубляж лежит в подпапке с тем же стеблем имени.
			{Name: "Anime - 01.mkv", Path: "Anime S02/Anime - 01.mkv", Length: 100},
			{Name: "Anime - 01.mka", Path: "Anime S02/RUS Sound/Anime - 01.mka", Length: 5},
			// ep2: без внешней дорожки.
			{Name: "Anime - 02.mkv", Path: "Anime S02/Anime - 02.mkv", Length: 100},
		},
	}))
	meta, _ := json.Marshal(map[string]any{"type": "tv", "id": 777, "season": 2})
	require.NoError(t, ctrl.db.SetDownloadsMeta(ih.HexString(), meta))

	req := httptest.NewRequest("GET", "/api/v1/library/lookup?id=777&type=tv&season=2", nil)
	rr := httptest.NewRecorder()
	ctrl.router.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code)

	var resp struct {
		Available bool `json:"available"`
		Files     []struct {
			Name     string `json:"name"`
			ExtAudio bool   `json:"ext_audio"`
		} `json:"files"`
	}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	require.True(t, resp.Available)
	require.Len(t, resp.Files, 2, "в files только видео, аудио-сосед не файл списка")
	assert.True(t, resp.Files[0].ExtAudio, "ep1 с .mka-соседом должен играть через /hls")
	assert.False(t, resp.Files[1].ExtAudio, "ep2 без внешней дорожки — обычный маршрут")
}
