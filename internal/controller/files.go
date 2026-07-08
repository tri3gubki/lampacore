// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

// File server over the download directory (FileStoragePath), used by Palinka's
// "Downloads" page:
//   - GET  /files/<path>/   → JSON directory listing [{name,type,size}]
//   - GET  /files/<path>    → stream the file (HTTP Range supported)
//   - DELETE /files/<path>  → remove the file/directory
//
// Paths are confined to FileStoragePath (traversal outside is rejected).
package controller

import (
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/tri3gubki/palinkacore/internal/api"
)

type fileEntry struct {
	Name string `json:"name"`
	Type string `json:"type"` // "directory" | "file"
	Size int64  `json:"size"`
}

func (c *Controller) registerFilesRoutes(r chi.Router) {
	r.Get("/files/*", c.filesServe)
	r.Method(http.MethodDelete, "/files/*", http.HandlerFunc(c.filesDelete))
}

// filesRoot returns the configured file-storage root, or "" if unset.
func (c *Controller) filesRoot() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.settings.FileStoragePath == nil {
		return ""
	}
	return *c.settings.FileStoragePath
}

// resolveFilesPath maps a request path under /files to an absolute path inside
// the storage root, rejecting any traversal that escapes the root.
func (c *Controller) resolveFilesPath(r *http.Request) (abs string, ok bool) {
	root := c.filesRoot()
	if root == "" {
		return "", false
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", false
	}
	// Резолвим симлинки самого корня (storage может быть смонтирован через
	// симлинк) — дальше сравниваем РЕАЛЬНЫЕ пути.
	if real, err := filepath.EvalSymlinks(absRoot); err == nil {
		absRoot = real
	}

	rel := chi.URLParam(r, "*")
	// filepath.Clean on a rooted path collapses any ".." so it cannot escape.
	clean := filepath.Clean("/" + rel)
	abs = filepath.Join(absRoot, clean)

	// Резолвим симлинки существующей части пути: ПРОМЕЖУТОЧНЫЙ симлинк-каталог
	// внутри storage мог бы увести serve/RemoveAll наружу (final-component Lstat
	// в filesDelete этого не ловит). Несуществующий хвост (ещё не созданный файл)
	// достраиваем к реальному предку.
	abs = evalSymlinksLenient(abs)

	if !withinRoot(abs, absRoot) {
		return "", false
	}
	return abs, true
}

// evalSymlinksLenient резолвит симлинки самого глубокого СУЩЕСТВУЮЩЕГО предка
// пути и дописывает к нему несуществующий хвост (filepath.EvalSymlinks на
// несуществующем пути возвращает ошибку — нам это не подходит для ещё не
// созданных файлов).
func evalSymlinksLenient(p string) string {
	rest := ""
	cur := p
	for {
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(real, rest)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p // дошли до корня, ничего не разрешилось — отдаём как есть
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}

// withinRoot проверяет, что abs лежит внутри root (или равен ему). На
// case-insensitive ФС (macOS) сравнение регистронезависимое, иначе точное.
func withinRoot(abs, root string) bool {
	if abs == root {
		return true
	}
	prefix := root + string(os.PathSeparator)
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		return strings.HasPrefix(strings.ToLower(abs), strings.ToLower(prefix))
	}
	return strings.HasPrefix(abs, prefix)
}

func (c *Controller) filesServe(w http.ResponseWriter, r *http.Request) {
	abs, ok := c.resolveFilesPath(r)
	if !ok {
		api.HTTPError(w, "file storage not configured or invalid path", http.StatusNotFound)
		return
	}

	fi, err := os.Stat(abs)
	if err != nil {
		api.HTTPError(w, "not found", http.StatusNotFound)
		return
	}

	if fi.IsDir() {
		c.serveDirListing(w, abs)
		return
	}
	// http.ServeFile handles Content-Type sniffing and HTTP Range requests.
	http.ServeFile(w, r, abs)
}

func (c *Controller) serveDirListing(w http.ResponseWriter, dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		api.HTTPError(w, err.Error(), http.StatusInternalServerError)
		return
	}

	out := make([]fileEntry, 0, len(entries))
	for _, e := range entries {
		// Hide dotfiles — notably the piece-completion DB (.torrent.db*) that
		// lives inside the storage root and isn't user content.
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		typ := "file"
		var size int64
		if e.IsDir() {
			typ = "directory"
		} else if info, err := e.Info(); err == nil {
			size = info.Size()
		}
		out = append(out, fileEntry{Name: e.Name(), Type: typ, Size: size})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })

	writeJSON(w, out)
}

func (c *Controller) filesDelete(w http.ResponseWriter, r *http.Request) {
	abs, ok := c.resolveFilesPath(r)
	if !ok {
		api.HTTPError(w, "file storage not configured or invalid path", http.StatusNotFound)
		return
	}
	// Behind the LAN facade we don't enforce a delete token; the X-Delete-Token
	// header Palinka sends is accepted and ignored.
	//
	// Defense-in-depth: отказать удалять, если target — символическая ссылка.
	// resolveFilesPath проверяет containment ВНУТРИ FileStoragePath, но если
	// внутри лежит ранее созданный symlink на наружу (например злоумышленник
	// положил .torrent с filename'ом, который при downloader.write создал
	// linked файл), RemoveAll прошёлся бы по симлинку. Lstat смотрит на сам
	// файл, не разыменовывая.
	if info, err := os.Lstat(abs); err == nil && info.Mode()&os.ModeSymlink != 0 {
		api.HTTPError(w, "refusing to delete symlinks", http.StatusBadRequest)
		return
	}
	if err := os.RemoveAll(abs); err != nil {
		api.HTTPError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
