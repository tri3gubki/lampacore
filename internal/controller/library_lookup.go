// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package controller

// Library lookup: "is this TMDB title/season already downloaded locally?".
//
// Lets the movie/series page, on "Смотреть", check for a local copy BEFORE
// searching trackers and play it from disk (Local-first playback, see
// LOCAL-PLAYBACK-PLAN.md). The join lives here because PalinkaCore holds all three
// pieces in one process: the TMDB↔infohash map (downloads meta), the torrent
// records, and the engine (live progress).
//
//	GET /api/v1/library/lookup?id=<tmdb>&type=movie|tv&season=<n?>
//
// Playback uses the existing stream endpoint /api/v1/stream/{hash}?index=<i>,
// which serves a file-storage torrent and waits for pieces — so even a
// still-downloading file is playable (sequential download).

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/anacrolix/torrent"
	"github.com/tri3gubki/palinkacore/internal/api"
	"github.com/tri3gubki/palinkacore/internal/utils"
)

var libraryVideoExtRe = regexp.MustCompile(`(?i)\.(mkv|mp4|avi|mov|m4v|webm|ts|m2ts|mpeg|mpg|wmv|flv|vob|ogv)$`)

type libraryFile struct {
	Index  int    `json:"index"`
	Name   string `json:"name"`
	Path   string `json:"path"`
	Length int64  `json:"length"`
	// OnDisk: файл уже создан на диске (есть данные) → клиент играет его ПРЯМОЙ
	// ссылкой /files/<path> (мгновенно, с именем). Нет → клиент идёт в поток
	// /stream (докачает + дождётся куска). Проверка через os.Stat, независимо
	// от того, в движке ли торрент.
	OnDisk bool `json:"on_disk"`
	// Complete: файл скачан ЦЕЛИКОМ (по движку, когда торрент жив; иначе
	// best-effort = OnDisk). Частично скачанный файл клиент обязан играть
	// ПОТОКОМ, а не прямой ссылкой: /files читает дыру нулями, перемотка в
	// нескачанную область зависала без докачки.
	Complete bool `json:"complete"`
	// ExtAudio: в раздаче есть внешняя аудио-дорожка с тем же стеблем имени
	// (рус. дубляж отдельным файлом) — клиент обязан играть через /hls
	// (склейка на бэке), иначе внешний плеер услышит только оригинал.
	// Без этого поля local-first пути теряли дубляж ext-аниме.
	ExtAudio bool `json:"ext_audio,omitempty"`
}

type libraryLookupResponse struct {
	Available bool          `json:"available"`
	Hash      string        `json:"hash,omitempty"`
	Name      string        `json:"name,omitempty"`
	Type      string        `json:"type,omitempty"`
	Progress  float64       `json:"progress"`
	Complete  bool          `json:"complete"`
	FileIndex int           `json:"file_index,omitempty"` // movie: main video file
	Files     []libraryFile `json:"files,omitempty"`      // video files (movie: 1, tv: episodes)
	Seasons   []int         `json:"seasons,omitempty"`    // batch (tv, no season): скачанные сезоны
}

func (c *Controller) libraryLookup(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	typ := strings.TrimSpace(r.URL.Query().Get("type"))
	if id == "" || (typ != "movie" && typ != "tv") {
		api.HTTPError(w, "id and type (movie|tv) are required", http.StatusBadRequest)
		return
	}
	// tv без season → БАТЧ: вернуть список скачанных сезонов (для бейджей «скачано»
	// в выборе сезона). С season → конкретный сезон (файлы для окна серий).
	season := -1
	batch := false
	if typ == "tv" {
		ss := strings.TrimSpace(r.URL.Query().Get("season"))
		if ss == "" {
			batch = true
		} else {
			s, err := strconv.Atoi(ss)
			if err != nil {
				api.HTTPError(w, "invalid season", http.StatusBadRequest)
				return
			}
			season = s
		}
	}

	metaMap, err := c.db.GetDownloadsMeta()
	if err != nil {
		writeJSON(w, libraryLookupResponse{Available: false})
		return
	}

	if batch {
		c.libraryDownloadedSeasons(w, id, metaMap)
		return
	}

	// Best matching downloaded torrent: prefer the most-complete, then largest.
	var best *libraryLookupResponse
	var bestProgress float64
	var bestSize int64

	for hashHex, raw := range metaMap {
		var m struct {
			Type   string          `json:"type"`
			ID     json.RawMessage `json:"id"`
			Season json.RawMessage `json:"season"`
		}
		if json.Unmarshal(raw, &m) != nil || m.Type != typ {
			continue
		}
		if jsonScalarString(m.ID) != id {
			continue
		}
		if typ == "tv" && jsonScalarInt(m.Season, -1) != season {
			continue
		}

		ih, ok := parseInfoHash(hashHex)
		if !ok {
			continue
		}
		t, err := c.db.GetTorrent(ih)
		if err != nil { // meta exists but torrent removed → not available
			continue
		}
		if t.Storage == nil || *t.Storage != api.File {
			continue
		}

		fsp := strings.TrimSpace(utils.Val(c.settings.FileStoragePath))
		// Живой торрент → точная per-file полнота из движка (BytesCompleted).
		var liveFiles []*torrent.File
		if to, ok := c.client.Torrent(ih); ok && to.Info() != nil {
			liveFiles = to.Files()
		}
		// Стебли внешних аудио-дорожек раздачи (та же логика, что /hls
		// matchExternalAudio): у какого видео есть отдельный рус-дубляж.
		audioStems := map[string]bool{}
		for _, f := range t.Files {
			if externalAudioExts[strings.ToLower(filepath.Ext(f.Path))] {
				audioStems[strings.ToLower(fileStem(f.Path))] = true
			}
		}
		vids := make([]libraryFile, 0, len(t.Files))
		for i, f := range t.Files {
			if libraryVideoExtRe.MatchString(f.Name) {
				onDisk := false
				var diskSize int64 = -1
				if fsp != "" {
					if st, e := os.Stat(filepath.Join(fsp, f.Path)); e == nil && st.Size() > 0 {
						onDisk = true
						diskSize = st.Size()
					}
				}
				complete := onDisk
				if i < len(liveFiles) && f.Length > 0 {
					complete = liveFiles[i].BytesCompleted() >= f.Length
				}
				// Гард усечения: piece completion может врать (файл усекли/
				// подменили руками, сбой диска). Файл КОРОЧЕ заявленного —
				// не complete: клиент пойдёт в /stream (самолечение), а не в
				// /files, который отдал бы обрубок как целый.
				if complete && f.Length > 0 && diskSize >= 0 && diskSize < f.Length {
					complete = false
				}
				vids = append(vids, libraryFile{Index: i, Name: f.Name, Path: f.Path, Length: f.Length, OnDisk: onDisk, Complete: complete,
					ExtAudio: audioStems[strings.ToLower(fileStem(f.Path))]})
			}
		}
		if len(vids) == 0 {
			continue
		}

		progress := 0.0
		if to, ok := c.client.Torrent(ih); ok && to.Info() != nil && to.Length() > 0 {
			progress = float64(to.BytesCompleted()) / float64(to.Length())
		}

		resp := libraryLookupResponse{
			Available: true,
			Hash:      hashHex,
			Name:      t.Name,
			Type:      typ,
			Progress:  progress,
			Complete:  progress >= 0.999,
		}
		if typ == "movie" {
			main := vids[0]
			for _, v := range vids {
				if v.Length > main.Length {
					main = v
				}
			}
			resp.FileIndex = main.Index
			resp.Files = []libraryFile{main}
		} else {
			resp.Files = vids
		}

		// Pick the best candidate (more progress wins; tie → larger total size).
		if best == nil || progress > bestProgress || (progress == bestProgress && t.TotalSize > bestSize) {
			r := resp
			best = &r
			bestProgress = progress
			bestSize = t.TotalSize
		}
	}

	if best == nil {
		writeJSON(w, libraryLookupResponse{Available: false})
		return
	}
	writeJSON(w, *best)
}

// libraryDownloadedSeasons returns which seasons of a tv show are downloaded
// (have an existing file-storage torrent with video files) — for the «скачано»
// badges in the season picker.
func (c *Controller) libraryDownloadedSeasons(w http.ResponseWriter, id string, metaMap map[string]json.RawMessage) {
	set := map[int]bool{}
	for hashHex, raw := range metaMap {
		var m struct {
			Type   string          `json:"type"`
			ID     json.RawMessage `json:"id"`
			Season json.RawMessage `json:"season"`
		}
		if json.Unmarshal(raw, &m) != nil || m.Type != "tv" {
			continue
		}
		if jsonScalarString(m.ID) != id {
			continue
		}
		sn := jsonScalarInt(m.Season, -1)
		if sn < 0 {
			continue
		}
		ih, ok := parseInfoHash(hashHex)
		if !ok {
			continue
		}
		t, err := c.db.GetTorrent(ih)
		if err != nil || t.Storage == nil || *t.Storage != api.File {
			continue
		}
		// Сезон «скачан» только если есть видеофайл РЕАЛЬНО на диске (os.Stat) —
		// иначе бейдж «⬇» врал бы для удалённых/нескачанных (метаданные t.Files
		// содержат все серии торрента независимо от диска).
		fsp := strings.TrimSpace(utils.Val(c.settings.FileStoragePath))
		for _, f := range t.Files {
			if !libraryVideoExtRe.MatchString(f.Name) || fsp == "" {
				continue
			}
			if st, e := os.Stat(filepath.Join(fsp, f.Path)); e == nil && st.Size() > 0 {
				set[sn] = true
				break
			}
		}
	}
	seasons := make([]int, 0, len(set))
	for s := range set {
		seasons = append(seasons, s)
	}
	sort.Ints(seasons)
	writeJSON(w, libraryLookupResponse{Available: len(seasons) > 0, Type: "tv", Seasons: seasons})
}

// jsonScalarString returns a JSON number/string scalar as a string ("12345"),
// so a TMDB id stored as number or string both match the string query param.
func jsonScalarString(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return ""
	}
	s = strings.Trim(s, `"`)
	return s
}

// jsonScalarInt parses a JSON number/string scalar to int, or def on failure.
func jsonScalarInt(raw json.RawMessage, def int) int {
	s := jsonScalarString(raw)
	if s == "" {
		return def
	}
	if n, err := strconv.Atoi(s); err == nil {
		return n
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil { // season as float ("5.0")
		return int(f)
	}
	return def
}
