// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

// Package cardigann implements a minimal, Cardigann-flavoured indexer engine:
// a single tracker is described declaratively in YAML (login + search + row
// selectors + per-field filters), and the engine drives an HTTP session,
// scrapes the results HTML, and yields indexers.Result values.
//
// The YAML schema here is PalinkaCore's own, loosely inspired by the original
// Cardigann/Jackett format. It is NOT wire-compatible with Jackett definitions
// — those are useful only as a reference for which selectors a tracker needs.
// Keeping our own schema lets us implement exactly the features we support
// (and reject anything we don't at load time) instead of silently mis-parsing
// a richer upstream format.
//
// This is the M5 building block; it plugs into the same indexers.Provider
// interface as the Torznab (M3) and Prowlarr (M2) providers.
package cardigann

import (
	"embed"
	"fmt"
	"io/fs"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

//go:embed definitions/*.yml
var embeddedDefinitions embed.FS

// Definition is a complete tracker description loaded from YAML.
type Definition struct {
	// ID is the stable identifier used as the provider/source id (e.g. "rutracker").
	ID string `yaml:"id"`
	// Name is a human-friendly tracker name.
	Name string `yaml:"name"`
	// Links are candidate base URLs; the first is used unless config overrides it.
	Links []string `yaml:"links"`
	// Caps describes supported categories / search types (advisory only for now).
	Caps Caps `yaml:"caps"`
	// Login describes how to authenticate, if the tracker is private.
	Login *Login `yaml:"login"`
	// Search describes the results request and how to scrape each row.
	Search Search `yaml:"search"`
}

// Caps is advisory capability metadata. The engine does not enforce it yet, but
// the controller can use it to decide which categories to forward.
type Caps struct {
	Categories map[string]string `yaml:"categories"`
}

// Login describes the authentication flow.
type Login struct {
	// Method is one of: "form" (GET the login page then POST inputs),
	// "post" (POST inputs directly), "cookie" (use a cookie from config).
	Method string `yaml:"method"`
	// Path is the login endpoint, relative to the base URL.
	Path string `yaml:"path"`
	// Inputs are templated form fields posted at login (form/post methods).
	Inputs map[string]string `yaml:"inputs"`
	// Test verifies an existing session is still valid.
	Test *LoginTest `yaml:"test"`
	// Error, when matched in the login response body, marks the login failed.
	Error *LoginError `yaml:"error"`
}

// LoginTest is a cheap request used to confirm a session is still authenticated.
type LoginTest struct {
	// Path is GET'd; a non-redirect 2xx is the baseline success signal.
	Path string `yaml:"path"`
	// Selector, when set, must match in the response for the session to be
	// considered alive (e.g. a "logout" link).
	Selector string `yaml:"selector"`
}

// LoginError detects a failed login from the response.
type LoginError struct {
	// Selector locates an element whose presence indicates an error.
	Selector string `yaml:"selector"`
	// Message, when set and found anywhere in the body, indicates an error.
	Message string `yaml:"message"`
}

// Search describes the results request and per-row scraping rules.
type Search struct {
	// Path is the search endpoint, relative to the base URL.
	Path string `yaml:"path"`
	// Method is "get" (default) or "post".
	Method string `yaml:"method"`
	// Encoding, when set (e.g. "windows-1251"), transcodes search query VALUES to
	// that charset before percent-encoding — for trackers (e.g. Megapeer) that
	// 404 on UTF-8 query params and demand a cp1251-encoded ?search=. Empty = UTF-8.
	Encoding string `yaml:"encoding"`
	// Inputs are templated query/form parameters ({{.Keywords}}, {{.Config.x}}).
	Inputs map[string]string `yaml:"inputs"`
	// Rows is the CSS selector matching one release row each.
	Rows string `yaml:"rows"`
	// Pages — сколько страниц листинга забирать ПОСЛЕДОВАТЕЛЬНО (дефолт 1).
	// Kinozal сортирует browse по дате и режет 50 строками: у шоу с богатой
	// выдачей свежак (S4) вытеснял старые сезоны (S1) за первую страницу —
	// «Извне» S1 оставался без кинозала (репорт 2026-07-02). PageInput — имя
	// query-параметра страницы, PageStart — номер первой (Kinozal: page, 0).
	Pages     int    `yaml:"pages"`
	PageInput string `yaml:"page_input"`
	PageStart int    `yaml:"page_start"`
	// Fields maps a logical field name (title, download, seeders, size, date,
	// magnet, infohash, leechers, category, id) to its extraction rule.
	Fields map[string]Field `yaml:"fields"`
	// HashResolver, when set, resolves a real info hash via a secondary request
	// per row — for private trackers (e.g. Kinozal) that expose neither a magnet
	// nor the hash in the results listing, only a details/download id.
	HashResolver *HashResolver `yaml:"hash_resolver"`
	// ApiHashResolver, when set, resolves info hashes for ALL rows in ONE batch
	// API request (instead of a heavy per-row page fetch). RuTracker exposes
	// https://api.rutracker.cc/v1/get_tor_hash?by=topic_id&val=ID1,ID2,... which
	// returns {"result":{"ID":"HASH",...}} — a separate, un-throttled host. Turns
	// ~15 throttled 140KB topic-page fetches into 1 instant request, killing the
	// RuTracker throttling at the root. HashResolver stays as a per-row fallback.
	ApiHashResolver *ApiHashResolver `yaml:"api_hash_resolver"`
	// BitrateResolver, when set, fetches a per-row detail page and parses the exact
	// video bitrate (MediaInfo) to refine ranking among the top candidates. ONLY
	// providers that declare it (e.g. Kinozal) pay the extra request — trackers
	// without it (e.g. RuTracker, which has no such page) skip bitrate entirely
	// instead of wasting one failed request per top row.
	BitrateResolver *BitrateResolver `yaml:"bitrate_resolver"`
	// Download, when set, fetches the actual .torrent file for a release id
	// through the authenticated session (Fix C). Lets the engine add a torrent
	// WITH metadata (instant) instead of a magnet that qBit/anacrolix must resolve
	// over DHT (~30s). Path is a template, e.g. "dl.php?id={{ .Fields.id }}".
	Download *DownloadResolver `yaml:"download"`
}

// DownloadResolver fetches the .torrent file for a release via its tracker id.
type DownloadResolver struct {
	// Path is a template (relative to base) for the .torrent download request.
	// The release id is available as {{ .Fields.id }}.
	Path string `yaml:"path"`
}

// ApiHashResolver batch-resolves info hashes via a JSON API returning
// {"result":{"<id>":"<40-hex-hash>", ...}} (RuTracker get_tor_hash shape).
type ApiHashResolver struct {
	// URL is a template with {{ .IDs }} (comma-joined row ids), e.g.
	// "https://api.rutracker.cc/v1/get_tor_hash?by=topic_id&val={{ .IDs }}".
	URL string `yaml:"url"`
	// IDField is the row field holding the id used in the batch (default "id").
	IDField string `yaml:"id_field"`
	// Chunk caps ids per request (URL-length safety). 0 → default 100.
	Chunk int `yaml:"chunk"`
}

// BitrateResolver fetches a per-row detail page whose body carries a MediaInfo
// block, from which the exact video bitrate is parsed.
type BitrateResolver struct {
	// Path is a template (relative to base) for the per-row request, e.g.
	// "details.php?id={{ .Fields.id }}".
	Path string `yaml:"path"`
}

// HashResolver fetches a per-row page and extracts a BitTorrent info hash from
// it, letting the engine synthesize a real magnet (playable via DHT, no auth
// needed downstream).
type HashResolver struct {
	// Path is a template (relative to base) for the per-row request. The row's
	// extracted fields are available as {{ .Fields.<name> }} (e.g. id).
	Path string `yaml:"path"`
	// Pattern is a regexp whose first capture group is the 40-char hex hash.
	Pattern string `yaml:"pattern"`
	// MaxResolve caps how many rows (top by seeders) get a secondary fetch, to
	// bound load on the tracker. 0 → a sane default.
	MaxResolve int `yaml:"max_resolve"`
	// Concurrency caps PARALLEL per-row fetches for THIS tracker. 0 → default.
	// Gentle trackers (RuTracker throttles aggressive bursts → 30s stalls) want a
	// low value (2); fast/tolerant ones (Kinozal) can use more.
	Concurrency int `yaml:"resolve_concurrency"`
}

// Field extracts one value from a row.
type Field struct {
	// Selector is relative to the row; empty means the row element itself.
	Selector string `yaml:"selector"`
	// Attribute, when set, reads that attribute instead of the element text.
	Attribute string `yaml:"attribute"`
	// Filters are applied left-to-right to the extracted string.
	Filters []Filter `yaml:"filters"`
	// Optional marks a field whose absence is not an error (default true for
	// everything except title/download — enforced by the provider, not here).
	Optional bool `yaml:"optional"`
}

// Filter is one post-processing step (regexp, replace, trim, dateparse, ...).
type Filter struct {
	Name string   `yaml:"name"`
	Args []string `yaml:"args"`
}

// LoadEmbedded parses every definition shipped in definitions/*.yml.
func LoadEmbedded() (map[string]*Definition, error) {
	return loadFromFS(embeddedDefinitions, "definitions")
}

// LoadEmbeddedByID returns a single embedded definition by id.
func LoadEmbeddedByID(id string) (*Definition, error) {
	defs, err := LoadEmbedded()
	if err != nil {
		return nil, err
	}
	d, ok := defs[id]
	if !ok {
		return nil, fmt.Errorf("cardigann: no embedded definition %q", id)
	}
	return d, nil
}

func loadFromFS(fsys fs.FS, dir string) (map[string]*Definition, error) {
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return nil, fmt.Errorf("cardigann: read definitions dir: %w", err)
	}
	out := make(map[string]*Definition)
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".yml") {
			continue
		}
		raw, err := fs.ReadFile(fsys, dir+"/"+e.Name())
		if err != nil {
			return nil, fmt.Errorf("cardigann: read %s: %w", e.Name(), err)
		}
		def, err := ParseDefinition(raw)
		if err != nil {
			return nil, fmt.Errorf("cardigann: parse %s: %w", e.Name(), err)
		}
		out[def.ID] = def
	}
	return out, nil
}

// ParseDefinition decodes and validates a single YAML definition.
func ParseDefinition(raw []byte) (*Definition, error) {
	var def Definition
	if err := yaml.Unmarshal(raw, &def); err != nil {
		return nil, fmt.Errorf("yaml: %w", err)
	}
	if err := def.validate(); err != nil {
		return nil, err
	}
	return &def, nil
}

func (d *Definition) validate() error {
	if d.ID == "" {
		return fmt.Errorf("definition is missing id")
	}
	if d.Search.Path == "" {
		return fmt.Errorf("%s: search.path is required", d.ID)
	}
	if d.Search.Rows == "" {
		return fmt.Errorf("%s: search.rows selector is required", d.ID)
	}
	if _, err := compileSelector(d.Search.Rows); err != nil {
		return fmt.Errorf("%s: invalid rows selector %q: %w", d.ID, d.Search.Rows, err)
	}
	for name, f := range d.Search.Fields {
		if f.Selector != "" {
			if _, err := compileSelector(f.Selector); err != nil {
				return fmt.Errorf("%s: field %q invalid selector %q: %w", d.ID, name, f.Selector, err)
			}
		}
		for _, flt := range f.Filters {
			if !knownFilter(flt.Name) {
				return fmt.Errorf("%s: field %q unknown filter %q", d.ID, name, flt.Name)
			}
			// regexp filter компилирует Args[0] на каждом применении —
			// если паттерн битый, ошибка всплывает только при первом
			// search-запросе, не на load. Ловим заранее.
			if flt.Name == filterRegexp && len(flt.Args) >= 1 {
				if _, err := regexp.Compile(flt.Args[0]); err != nil {
					return fmt.Errorf("%s: field %q filter regexp pattern %q invalid: %w",
						d.ID, name, flt.Args[0], err)
				}
			}
		}
	}
	if d.Search.HashResolver != nil {
		hr := d.Search.HashResolver
		if hr.Pattern == "" {
			return fmt.Errorf("%s: hash_resolver.pattern is required", d.ID)
		}
		re, err := regexp.Compile(hr.Pattern)
		if err != nil {
			return fmt.Errorf("%s: hash_resolver.pattern %q invalid: %w", d.ID, hr.Pattern, err)
		}
		// Hash вытаскивается из первой capture group (см. cardigann.go).
		// Без неё извлечение всегда вернёт "" и hash-резолв молча провалится.
		if re.NumSubexp() < 1 {
			return fmt.Errorf("%s: hash_resolver.pattern must have at least one capture group", d.ID)
		}
	}
	if d.Login != nil {
		switch d.Login.Method {
		case loginForm, loginPost, loginCookie:
		default:
			return fmt.Errorf("%s: unsupported login.method %q", d.ID, d.Login.Method)
		}
		if d.Login.Method != loginCookie && d.Login.Path == "" {
			return fmt.Errorf("%s: login.path is required for method %q", d.ID, d.Login.Method)
		}
		if d.Login.Test != nil && d.Login.Test.Selector != "" {
			if _, err := compileSelector(d.Login.Test.Selector); err != nil {
				return fmt.Errorf("%s: login.test.selector invalid: %w", d.ID, err)
			}
		}
		if d.Login.Error != nil && d.Login.Error.Selector != "" {
			if _, err := compileSelector(d.Login.Error.Selector); err != nil {
				return fmt.Errorf("%s: login.error.selector invalid: %w", d.ID, err)
			}
		}
	}
	return nil
}

// BaseURL returns the configured base URL, falling back to the first link.
func (d *Definition) BaseURL(config map[string]string) string {
	if config != nil {
		if v := strings.TrimRight(config["base_url"], "/"); v != "" {
			return v
		}
	}
	if len(d.Links) > 0 {
		return strings.TrimRight(d.Links[0], "/")
	}
	return ""
}
