// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package cardigann

import "testing"

func TestLoadEmbedded(t *testing.T) {
	defs, err := LoadEmbedded()
	if err != nil {
		t.Fatalf("LoadEmbedded: %v", err)
	}
	// Целевой стек: kinozal — единственная встроенная definition (rutracker
	// живёт в mytracker-индексе, его cardigann-yml удалён 2026-07-03).
	if _, ok := defs["kinozal"]; !ok {
		t.Fatalf("kinozal definition not loaded; have %v", keys(defs))
	}

	kz, err := LoadEmbeddedByID("kinozal")
	if err != nil {
		t.Fatalf("LoadEmbeddedByID kinozal: %v", err)
	}
	if kz.Name != "Kinozal" {
		t.Errorf("Name = %q", kz.Name)
	}
	// Kinozal логинится формой (POST takelogin.php).
	if kz.Login == nil || kz.Login.Method != loginPost {
		t.Errorf("login method = %+v", kz.Login)
	}
	// Битрейт конфиго-управляем: kinozal объявляет bitrate_resolver (details.php).
	if kz.Search.BitrateResolver == nil || kz.Search.BitrateResolver.Path == "" {
		t.Error("kinozal must declare bitrate_resolver.path")
	}
	if kz.Search.Rows == "" {
		t.Error("search rows selector empty")
	}
	if kz.BaseURL(nil) != "https://kinozal.tv" {
		t.Errorf("BaseURL = %q", kz.BaseURL(nil))
	}
	if kz.BaseURL(map[string]string{"base_url": "http://mirror.local/"}) != "http://mirror.local" {
		t.Error("config base_url override not applied")
	}
}

func TestParseDefinitionValidation(t *testing.T) {
	bad := map[string]string{
		"missing id": `
search:
  path: /s
  rows: tr
`,
		"missing search path": `
id: x
search:
  rows: tr
`,
		"missing rows": `
id: x
search:
  path: /s
`,
		"bad rows selector": `
id: x
search:
  path: /s
  rows: "a > b"
`,
		"unknown filter": `
id: x
search:
  path: /s
  rows: tr
  fields:
    title:
      selector: a
      filters:
        - name: bogus
`,
		"bad login method": `
id: x
login:
  method: oauth
  path: /login
search:
  path: /s
  rows: tr
`,
	}
	for name, raw := range bad {
		if _, err := ParseDefinition([]byte(raw)); err == nil {
			t.Errorf("%s: expected validation error", name)
		}
	}

	good := `
id: ok
name: OK
links:
  - https://ok.test
search:
  path: /search
  rows: tr.row
  fields:
    title:
      selector: a.title
    seeders:
      selector: td.s
`
	if _, err := ParseDefinition([]byte(good)); err != nil {
		t.Errorf("valid definition rejected: %v", err)
	}
}

func keys(m map[string]*Definition) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
