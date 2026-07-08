// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

// Package jacred queries a self-hosted JacRed aggregator
// (github.com/jacred-fdb/jacred) via its native JSON API. JacRed scrapes many
// Russian trackers into a CACHED file-database and already resolves
// magnet+infohash+seeders+size, so results are instant and survive a tracker
// being offline — no per-row hash/bitrate resolution (unlike the cardigann
// scrapers). Used to make RuTracker stable from networks where it's blocked:
// JacRed runs on a clean network, the client just reads its cache.
package jacred

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/tri3gubki/palinkacore/internal/indexers"
)

const defaultTimeout = 20 * time.Second

// btih hex (v1) inside a magnet URI.
var infoHashRe = regexp.MustCompile(`(?i)btih:([0-9a-fA-F]{40})`)

// Provider implements indexers.Provider against JacRed's /api/v1.0/torrents.
type Provider struct {
	id      string
	baseURL string
	apiKey  string
	client  *http.Client
}

// New builds a JacRed provider. baseURL is the instance root (e.g.
// http://100.91.58.60:9117); apiKey is JacRed's configured apikey (empty if the
// instance runs without one).
func New(id, baseURL, apiKey string) *Provider {
	return &Provider{
		id:      id,
		baseURL: strings.TrimRight(baseURL, "/"),
		apiKey:  apiKey,
		client:  &http.Client{Timeout: defaultTimeout},
	}
}

// ID implements indexers.Provider.
func (p *Provider) ID() string { return p.id }

// jacredItem is one torrent from JacRed's /api/v1.0/torrents JSON array.
type jacredItem struct {
	Tracker    string `json:"tracker"`
	Title      string `json:"title"`
	Size       int64  `json:"size"`
	Sid        int    `json:"sid"` // seeders
	Pir        int    `json:"pir"` // leechers
	Magnet     string `json:"magnet"`
	CreateTime string `json:"createTime"` // "2006-01-02T15:04:05" (no tz)
}

// Search implements indexers.Provider: one GET to JacRed, map JSON → Result.
func (p *Provider) Search(ctx context.Context, q indexers.Query) ([]indexers.Result, error) {
	vals := url.Values{"search": {q.Text}}
	if p.apiKey != "" {
		vals.Set("apikey", p.apiKey)
	}
	endpoint := p.baseURL + "/api/v1.0/torrents?" + vals.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("jacred %s: %w", p.id, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("jacred %s: request %s returned status %d", p.id, endpoint, resp.StatusCode)
	}

	var items []jacredItem
	if err := json.NewDecoder(resp.Body).Decode(&items); err != nil {
		return nil, fmt.Errorf("jacred %s: decode: %w", p.id, err)
	}

	out := make([]indexers.Result, 0, len(items))
	for _, it := range items {
		if it.Magnet == "" {
			continue // нечего отдавать без магнита
		}
		r := indexers.Result{
			Title:     it.Title,
			Magnet:    it.Magnet,
			Indexer:   it.Tracker,
			SizeBytes: it.Size,
			Seeders:   it.Sid,
			Leechers:  it.Pir,
			// JacRed is the CACHE/fallback: a live native tracker copy of the same
			// release wins on dedupe (fresher seeders); JacRed fills the gaps.
			Fallback: true,
		}
		if m := infoHashRe.FindStringSubmatch(it.Magnet); m != nil {
			r.InfoHash = strings.ToLower(m[1])
		}
		if t, err := time.Parse("2006-01-02T15:04:05", it.CreateTime); err == nil {
			r.PublishDate = t
		}
		out = append(out, r)
	}
	return out, nil
}
