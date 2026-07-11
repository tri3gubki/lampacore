// SPDX-FileCopyrightText: 2026 TorrPlay
// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package controller

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/tri3gubki/palinkacore/internal/api"
	"github.com/tri3gubki/palinkacore/internal/utils"
)

func (c *Controller) QBittorrentAddTorrent(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(multipartFormMaxMemory); err != nil {
		api.HTTPError(w, fmt.Sprintf("failed to parse multipart form: %v", err), http.StatusBadRequest)
		return
	}

	category := r.FormValue("category")

	// Handle torrent URLs (magnets).
	if urls := r.FormValue("urls"); urls != "" {
		magnets := strings.Split(urls, "\n")
		for _, m := range magnets {
			m = strings.TrimSpace(m)
			if m == "" {
				continue
			}

			// Validate synchronously (cheap) so a malformed magnet still 400s.
			if _, err := metainfo.ParseMagnetV2Uri(m); err != nil {
				api.HTTPError(w, fmt.Sprintf("invalid magnet URI: %v", err), http.StatusBadRequest)
				return
			}

			// Fix A: resolve metadata + persist in the BACKGROUND so this request
			// returns immediately, instead of blocking up to 30s on GotInfo. The
			// torrent appears on the Downloads page once its goroutine finishes —
			// ~1s when the real .torrent is fetched (Fix C), longer on magnet/DHT
			// fallback. context.Background: the request ctx dies when we respond.
			magnet := m
			go c.addTorrentBackground(magnet, category)
		}

		_, _ = w.Write([]byte("Ok."))
		return
	}

	// Handle torrent files.
	if r.MultipartForm != nil && r.MultipartForm.File != nil {
		if files, ok := r.MultipartForm.File["torrents"]; ok {
			for _, fileHeader := range files {
				file, err := fileHeader.Open()
				if err != nil {
					api.HTTPError(w, fmt.Sprintf("failed to open torrent file: %v", err), http.StatusInternalServerError)
					return
				}

				meta, err := metainfo.Load(file)
				file.Close()
				if err != nil {
					api.HTTPError(w, fmt.Sprintf("invalid torrent file: %v", err), http.StatusUnsupportedMediaType)
					return
				}

				// Magnet string for the DB record (display/identity only).
				magnetStr := ""
				if mv2, e := meta.MagnetV2(); e == nil {
					magnetStr = mv2.String()
				}

				// Fix B: add WITH the embedded info dict → to.GotInfo() fires
				// immediately, no 30s metadata wait. (The previous path did
				// meta.MagnetV2()→addTorrentByMagnet, throwing the metadata away
				// and re-resolving over DHT.)
				to, err := c.loadTorrentFromMeta(meta, api.File)
				if err != nil {
					api.HandleError(w, err)
					return
				}

				select {
				case <-to.GotInfo():
				case <-time.After(gotInfoTimeout):
					to.Drop()
					<-to.Closed()
					api.HTTPError(w, gotInfoTimeoutMsg, http.StatusGatewayTimeout)
					return
				}

				req := api.TorrentAdd{
					Magnet:  &magnetStr,
					Storage: utils.Ptr(api.File),
				}
				if category != "" {
					req.Category = &category
				}

				c.mu.Lock()
				_, err = c.createTorrentInDBLocked(to, req)
				c.mu.Unlock()

				to.Drop()
				<-to.Closed()

				if err != nil {
					var apiErr api.Error
					if !errors.As(err, &apiErr) || apiErr.Code != http.StatusConflict {
						api.HandleError(w, err)
						return
					}
				}
			}

			_, _ = w.Write([]byte("Ok."))
			return
		}
	}

	api.HTTPError(w, "no torrents or urls provided", http.StatusBadRequest)
}
