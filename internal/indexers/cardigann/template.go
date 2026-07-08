// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package cardigann

import (
	"bytes"
	"fmt"
	"text/template"
)

// templateContext is the data made available to definition templates.
//
// Definitions use Go text/template syntax (our own format, so this is fully
// under our control):
//
//	inputs:
//	  nm: "{{ .Keywords }}"
//	  o:  "10"
//	login:
//	  inputs:
//	    login_username: "{{ .Config.username }}"
//	    login_password: "{{ .Config.password }}"
type templateContext struct {
	// Keywords is the free-text search query.
	Keywords string
	// Type is the search type ("search" for movies, "tvsearch" for series, ""
	// when unspecified) — lets a definition pick a tracker category, e.g.
	// {{if eq .Type "tvsearch"}}1001{{end}}.
	Type string
	// Anim is true for animation/anime — lets a definition drop its category
	// filter, since such titles live in separate tracker categories.
	Anim bool
	// Config exposes user-supplied configuration (credentials, base_url, ...).
	Config map[string]string
	// Fields exposes a row's already-extracted field values, used by the
	// hash-resolver path template (e.g. {{ .Fields.id }}).
	Fields map[string]string
}

// render expands a single template string against ctx. An empty template
// renders to "" without touching the parser.
func render(tmpl string, ctx templateContext) (string, error) {
	if tmpl == "" {
		return "", nil
	}
	// Funcs(empty FuncMap) — defense-in-depth: явный пустой реестр функций
	// не даёт definition'ам случайно вызывать методы templateContext или
	// inherit'нуть будущие глобальные funcs (которых сейчас нет, но мог бы
	// кто-то добавить). Шаблоны должны только подставлять поля {{.Keywords}}
	// и т.п., без вычислений.
	t, err := template.New("cardigann").
		Option("missingkey=zero").
		Funcs(template.FuncMap{}).
		Parse(tmpl)
	if err != nil {
		return "", fmt.Errorf("cardigann: parse template %q: %w", tmpl, err)
	}
	var buf bytes.Buffer
	if err := t.Execute(&buf, ctx); err != nil {
		return "", fmt.Errorf("cardigann: execute template %q: %w", tmpl, err)
	}
	return buf.String(), nil
}

// renderInputs expands every value in an inputs map. Keys are never templated.
func renderInputs(inputs map[string]string, ctx templateContext) (map[string]string, error) {
	if len(inputs) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(inputs))
	for k, v := range inputs {
		rendered, err := render(v, ctx)
		if err != nil {
			return nil, err
		}
		out[k] = rendered
	}
	return out, nil
}
