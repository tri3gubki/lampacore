// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT
//
// Простой навигатор файловой системы для выбора папки хранилища загрузок из
// интерфейса Palinka. Пользователю не нужно знать docker-пробросы: он видит
// список смонтированных областей (том /downloads + проброшенные /mnt, /media)
// и ходит по подпапкам кликами. Контейнер видит ровно то, что ему
// примонтировали в compose — этот эндпоинт лишь показывает доступное.
package controller

import (
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/go-chi/chi/v5"
)

// fsRoots — «корни», с которых начинается навигатор. Показываем только реально
// существующие: том загрузок всегда есть, /mnt|/media появляются, если
// проброшены в compose (широкий проброс `- /mnt:/mnt` делает доступными все
// диски хоста без правки compose под каждую папку). /data не показываем:
// это внутренний том базы PalinkaCore, загрузкам там не место.
var fsRoots = []string{"/downloads", "/mnt", "/media"}

type fsEntry struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

type fsListResponse struct {
	Path       string    `json:"path"`        // текущая папка ("" = экран корней)
	Parent     *string   `json:"parent"`      // родитель для кнопки «назад» (nil на корнях)
	AtRoot     bool      `json:"at_root"`     // true → показаны корни, не содержимое
	Entries    []fsEntry `json:"entries"`     // подпапки (файлы не показываем)
	Writable   bool      `json:"writable"`    // можно ли сюда сохранять
	FreeBytes  uint64    `json:"free_bytes"`  // свободно на разделе
	TotalBytes uint64    `json:"total_bytes"` // весь раздел
}

func (c *Controller) registerFSRoutes(r chi.Router) {
	r.Get("/api/v1/fs/list", c.fsList)
}

// underAllowedRoot проверяет, что очищенный путь лежит внутри одного из корней
// (или сам является корнем) — защита от traversal за пределы проброшенных зон.
func underAllowedRoot(clean string) bool {
	for _, root := range fsRoots {
		if clean == root || strings.HasPrefix(clean, root+string(os.PathSeparator)) {
			return true
		}
	}
	return false
}

func (c *Controller) fsList(w http.ResponseWriter, r *http.Request) {
	raw := strings.TrimSpace(r.URL.Query().Get("path"))

	// Пустой путь → экран корней: перечисляем существующие смонтированные области.
	if raw == "" {
		entries := make([]fsEntry, 0, len(fsRoots))
		for _, root := range fsRoots {
			if fi, err := os.Stat(root); err == nil && fi.IsDir() {
				entries = append(entries, fsEntry{Name: root, Path: root})
			}
		}
		writeJSON(w, fsListResponse{Path: "", Parent: nil, AtRoot: true, Entries: entries})
		return
	}

	clean := filepath.Clean(raw)
	if !filepath.IsAbs(clean) || !underAllowedRoot(clean) {
		http.Error(w, "path outside allowed roots", http.StatusForbidden)
		return
	}

	// Не ходим по symlink наружу: резолвим реальный путь и повторно проверяем корень.
	if real, err := filepath.EvalSymlinks(clean); err == nil {
		if !underAllowedRoot(real) {
			http.Error(w, "path resolves outside allowed roots", http.StatusForbidden)
			return
		}
		clean = real
	}

	dirents, err := os.ReadDir(clean)
	if err != nil {
		http.Error(w, "cannot read directory", http.StatusBadRequest)
		return
	}

	entries := make([]fsEntry, 0, len(dirents))
	for _, d := range dirents {
		// Только папки (в них складывают загрузки), скрытые пропускаем.
		if !d.IsDir() || strings.HasPrefix(d.Name(), ".") {
			continue
		}
		entries = append(entries, fsEntry{Name: d.Name(), Path: filepath.Join(clean, d.Name())})
	}
	sort.Slice(entries, func(i, j int) bool {
		return strings.ToLower(entries[i].Name) < strings.ToLower(entries[j].Name)
	})

	// Родитель для «назад»: nil, если clean — сам корень (кнопка ведёт на экран корней).
	var parent *string
	isRoot := false
	for _, root := range fsRoots {
		if clean == root {
			isRoot = true
			break
		}
	}
	if !isRoot {
		p := filepath.Dir(clean)
		parent = &p
	}

	resp := fsListResponse{
		Path:     clean,
		Parent:   parent,
		AtRoot:   false,
		Entries:  entries,
		Writable: isWritableDir(clean),
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(clean, &st); err == nil {
		resp.FreeBytes = uint64(st.Bavail) * uint64(st.Bsize)
		resp.TotalBytes = uint64(st.Blocks) * uint64(st.Bsize)
	}
	writeJSON(w, resp)
}

// isWritableDir пробует создать временный файл — честная проверка прав записи
// (bind-mount может быть ro, а stat об этом не скажет).
func isWritableDir(dir string) bool {
	f, err := os.CreateTemp(dir, ".palinka-write-test-")
	if err != nil {
		return false
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return true
}
