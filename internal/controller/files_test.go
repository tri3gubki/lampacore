// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package controller

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/oapi-codegen/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tri3gubki/palinkacore/internal/utils"
)

// withFileStorage points the controller's FileStoragePath at a temp dir seeded
// with a small download tree.
func seedDownloads(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "Show", "Season 1"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "Show", "Season 1", "E01.mkv"), []byte("video-bytes-here"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(root, "Movie.mp4"), []byte("movie-bytes"), 0644))
	// A dotfile (e.g. the piece-completion DB) must be hidden from listings.
	require.NoError(t, os.WriteFile(filepath.Join(root, ".torrent.db"), []byte("x"), 0644))
	return root
}

func withFileStorage(root string) testControllerOpt {
	return func(c *Controller) { c.settings.FileStoragePath = utils.Ptr(root) }
}

func TestFilesListRoot(t *testing.T) {
	root := seedDownloads(t)
	ctrl, cleanup := newTestController(t, withFileStorage(root))
	defer cleanup()

	rr := doGet(t, ctrl.router, "/files/")
	require.Equal(t, http.StatusOK, rr.Code)

	var entries []fileEntry
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &entries))
	require.Len(t, entries, 2)
	// Sorted: "Movie.mp4" < "Show".
	assert.Equal(t, "Movie.mp4", entries[0].Name)
	assert.Equal(t, "file", entries[0].Type)
	assert.Equal(t, "Show", entries[1].Name)
	assert.Equal(t, "directory", entries[1].Type)
}

func TestFilesListSubdir(t *testing.T) {
	root := seedDownloads(t)
	ctrl, cleanup := newTestController(t, withFileStorage(root))
	defer cleanup()

	rr := doGet(t, ctrl.router, "/files/Show/Season%201/")
	require.Equal(t, http.StatusOK, rr.Code)

	var entries []fileEntry
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &entries))
	require.Len(t, entries, 1)
	assert.Equal(t, "E01.mkv", entries[0].Name)
	assert.Equal(t, "file", entries[0].Type)
}

func TestFilesStreamFileWithRange(t *testing.T) {
	root := seedDownloads(t)
	ctrl, cleanup := newTestController(t, withFileStorage(root))
	defer cleanup()

	// Full file.
	rr := doGet(t, ctrl.router, "/files/Movie.mp4")
	require.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, "movie-bytes", rr.Body.String())

	// Range request → 206 Partial Content.
	resp := testutil.NewRequest().Get("/files/Movie.mp4").WithHeader("Range", "bytes=0-4").GoWithHTTPHandler(t, ctrl.router).Recorder
	assert.Equal(t, http.StatusPartialContent, resp.Code)
	assert.Equal(t, "movie", resp.Body.String())
}

func TestFilesDelete(t *testing.T) {
	root := seedDownloads(t)
	ctrl, cleanup := newTestController(t, withFileStorage(root))
	defer cleanup()

	resp := testutil.NewRequest().Delete("/files/Movie.mp4").WithHeader("X-Delete-Token", "anything").GoWithHTTPHandler(t, ctrl.router).Recorder
	require.Equal(t, http.StatusNoContent, resp.Code)

	_, err := os.Stat(filepath.Join(root, "Movie.mp4"))
	assert.True(t, os.IsNotExist(err), "file should be gone")
}

func TestFilesTraversalRejected(t *testing.T) {
	root := seedDownloads(t)
	ctrl, cleanup := newTestController(t, withFileStorage(root))
	defer cleanup()

	// Attempt to escape the storage root.
	rr := doGet(t, ctrl.router, "/files/../../etc/passwd")
	// Either cleaned to root-relative (404 not found inside root) — never 200 with passwd.
	assert.NotEqual(t, http.StatusOK, rr.Code)
}

// Симлинк-каталог ВНУТРИ storage, указывающий наружу, не должен позволять ни
// читать, ни удалять файлы за пределами storage (final-component Lstat в
// filesDelete этого не ловит — нужен резолв симлинков предков в resolveFilesPath).
func TestFilesIntermediateSymlinkRejected(t *testing.T) {
	root := seedDownloads(t)

	// secret/ снаружи storage; внутри storage кладём симлинк escape → secret.
	outside := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("top-secret"), 0644))
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}

	ctrl, cleanup := newTestController(t, withFileStorage(root))
	defer cleanup()

	// Чтение через симлинк-каталог → НЕ 200 (наружу не пускаем).
	rr := doGet(t, ctrl.router, "/files/escape/secret.txt")
	assert.NotEqual(t, http.StatusOK, rr.Code, "must not serve files via intermediate symlink")

	// Удаление через симлинк-каталог → отклонено; secret.txt снаружи цел.
	del := testutil.NewRequest().Delete("/files/escape/secret.txt").WithHeader("X-Delete-Token", "x").GoWithHTTPHandler(t, ctrl.router).Recorder
	assert.NotEqual(t, http.StatusNoContent, del.Code, "must not delete via intermediate symlink")
	_, err := os.Stat(filepath.Join(outside, "secret.txt"))
	assert.NoError(t, err, "outside file must still exist")
}

func TestFilesNotConfigured(t *testing.T) {
	ctrl, cleanup := newTestController(t) // FileStoragePath defaults to ""
	defer cleanup()

	rr := doGet(t, ctrl.router, "/files/")
	assert.Equal(t, http.StatusNotFound, rr.Code)
}
