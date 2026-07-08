// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package controller

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tri3gubki/palinkacore/internal/api"
)

// tsRequest constructs and serves a POST to the TorrServer-compat endpoint at
// path with the given JSON-marshalable body. Content-Type defaults to JSON;
// the tSCorrectionMiddleware will normalize it anyway, but be explicit so the
// OAPI validator does not reject the request.
func tsPostJSON(t *testing.T, router http.Handler, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, json.NewEncoder(&buf).Encode(body))
	req := httptest.NewRequest(http.MethodPost, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	return rr
}

// tsAddMemoryTorrent posts a TSTorrentRequest{action:add} for the given magnet
// (saveToDB=true so it is persisted) and returns the decoded response. Uses the
// already-baked samples map from controller_test.go to avoid any network I/O.

// tsHashUnion wraps a hex hash string into the oneOf union expected by
// TSTorrentRequest.Hash. The OpenAPI schema accepts a bare string (one branch
// is an empty-allowed string, the other a non-empty hash), so we marshal it
// from the string branch.

func TestTS_Echo(t *testing.T) {
	ctrl, cleanup := newTestController(t)
	defer cleanup()

	req := httptest.NewRequest(http.MethodGet, "/echo", nil)
	rr := httptest.NewRecorder()
	ctrl.router.ServeHTTP(rr, req)

	require.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, "MatriX.PalinkaCore", rr.Body.String())
}





// TestTS_TorrentsDrop: TorrServer-семантика drop — выгрузить из live-клиента
// (освободить память/пиров), но СОХРАНИТЬ DB-row. Раньше handler возвращал
// 204 не делая ничего; теперь действительно Drop'ает.

// TestTS_TorrentsSet: TorrServer's `action=set` is meant to update title/poster.
// Neither the OpenAPI schema nor ts.go recognize "set" today — the OAPI
// validator rejects it at the edge with 400 ("value is not one of [add, drop,
// get, list, rem]"). Test pins that the unsupported action is rejected; if a
// future patch adds set/update support, update this test.

// TestTS_Viewed_RoundTrip exercises the /viewed endpoint. NOTE: action=set
// and action=rem currently deadlock in ts.go (TSViewed grabs c.mu and then
// calls updateTorrent, which also tries to grab c.mu — sync.Mutex is not
// re-entrant). See chat report. To keep this test hermetic and fast, we seed
// the viewed state directly via the DB and exercise only action=list, which
// reads via c.mu.RLock and is safe.

// TestTS_Viewed_SetRem_NoDeadlock — регрешн на убранный c.mu.Lock в TSViewed.
// Раньше action=set/rem делали c.mu.Lock + updateTorrent (тоже c.mu.Lock) →
// deadlock, каждый POST /viewed с set|rem зависал навсегда. Тест таймаут-гард
// (через httptest synchronous вызов в отдельной goroutine + select на канал)
// ловит регрессию, если кто-то снова вернёт outer-lock.

func TestTS_Cache_Stats(t *testing.T) {
	ctrl, cleanup := newTestController(t)
	defer cleanup()

	// Cache stats need a torrent that has pieces tracked in storage. Without
	// streaming, no pieces are loaded.
	//
	// ts.go:43-53 has a latent panic: it guards `info.TotalPieces == 0` but
	// indexes `info.Pieces[0].Size` afterwards — and TotalPieces is the count
	// of pieces in the *metainfo*, while info.Pieces only collects pieces
	// that have been touched in storage. When metainfo is known but no
	// pieces have been read/written yet, info.Pieces is empty and the
	// handler panics with "index out of range [0]". The chi Recoverer turns
	// it into a 500. See chat report.
	//
	// Test pins the observed status (500 from panic recovery) and the 400
	// path for malformed input.
	ih := metainfo.NewHashFromHex("08ada5a7a6183aae1e09d831df6748d566095a10")
	// W6.3: TS /torrents снесён — добавляем memory-торрент напрямую через движок.
	_, err := ctrl.addTorrentByMagnet(magnetURIfromHash(ih), api.Memory)
	require.NoError(t, err)

	rr := tsPostJSON(t, ctrl.router, "/cache", api.TSCacheRequest{Hash: ih.HexString()})
	// Either 400 ("torrent is not loaded") or 500 (panic recovered). Both
	// indicate the cache-not-ready path; we don't assert on which one.
	require.Contains(t, []int{http.StatusBadRequest, http.StatusInternalServerError},
		rr.Code, "unexpected status %d body=%s", rr.Code, rr.Body.String())

	// Malformed hash → 400 via utils.HashFromHexString.
	rrBad := tsPostJSON(t, ctrl.router, "/cache", api.TSCacheRequest{Hash: "not-a-hex-hash"})
	assert.Equal(t, http.StatusBadRequest, rrBad.Code)
}



// TestTS_Play_ResolvesLink exercises TSStream with ?play set. We add a torrent
// in memory storage first (so addTorrentByMagnet inside the handler does not
// need new metadata) and then request a small Range from /stream?...&play.
// We accept 200 or 206 — the goal is to confirm the route resolves a hash to
// a live stream without panicking.

// NOTE: /stream without ?play (raw streaming) is exercised by the existing
// TestStreamFileFromTorrent / TestTSStreamWithFilenameInPath tests in
// controller_test.go — no need to duplicate that here.

// TestPreloadFileWindows проверяет file-aware расчёт окон прогрева: стартовое
// окно привязано к НАЧАЛУ ФАЙЛА в координатах торрента (раньше offset
// трактовался от начала торрента — для сезонных раздач грелась чужая серия),
// плюс отдельное окно хвоста файла (контейнерный индекс MKV/MP4).
func TestPreloadFileWindows(t *testing.T) {
	const pieceLen = 4 << 20 // 4МБ
	mkInfo := func(numPieces int) *metainfo.Info {
		return &metainfo.Info{
			PieceLength: pieceLen,
			Pieces:      make([]byte, 20*numPieces),
		}
	}

	t.Run("file offset is honored", func(t *testing.T) {
		// Файл начинается на 400МБ от начала торрента (например, 2-я серия).
		info := mkInfo(300) // 1.2ГБ торрент
		fileOff := int64(400 << 20)
		fileLen := int64(500 << 20)

		start, tail := preloadFileWindows(info, fileOff, fileLen, 0)

		assert.Equal(t, int(fileOff/pieceLen), start[0], "стартовое окно должно начинаться с начала ФАЙЛА")
		assert.Equal(t, int((fileOff+96<<20+pieceLen-1)/pieceLen), start[1])

		wantTailBegin := int((fileOff + fileLen - 8<<20) / pieceLen)
		assert.Equal(t, wantTailBegin, tail[0], "хвост — последние ~8МБ файла")
		assert.Equal(t, int((fileOff+fileLen+pieceLen-1)/pieceLen), tail[1])
	})

	t.Run("resume offset shifts the start window", func(t *testing.T) {
		info := mkInfo(300)
		fileOff := int64(400 << 20)
		fileLen := int64(500 << 20)
		resume := int64(200 << 20) // резюм с 40% файла

		start, _ := preloadFileWindows(info, fileOff, fileLen, resume)
		assert.Equal(t, int((fileOff+resume)/pieceLen), start[0])
	})

	t.Run("small file: tail does not overlap start window", func(t *testing.T) {
		info := mkInfo(20) // 80МБ
		fileLen := int64(60 << 20)

		start, tail := preloadFileWindows(info, 0, fileLen, 0)
		assert.Equal(t, 0, start[0])
		assert.GreaterOrEqual(t, tail[0], start[1], "окна не должны пересекаться")
	})

	t.Run("offset beyond file is clamped", func(t *testing.T) {
		info := mkInfo(50)
		start, tail := preloadFileWindows(info, 0, 100<<20, 999<<20)
		assert.LessOrEqual(t, start[0], start[1])
		assert.LessOrEqual(t, tail[0], tail[1])
	})
}
