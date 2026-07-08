// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package cardigann

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Supported filter names. A definition referencing anything else is rejected at
// load time by validate().
const (
	filterRegexp      = "regexp"
	filterReplace     = "replace"
	filterTrim        = "trim"
	filterPrepend     = "prepend"
	filterAppend      = "append"
	filterDateparse   = "dateparse"
	filterQuerystring = "querystring"
)

func knownFilter(name string) bool {
	switch name {
	case filterRegexp, filterReplace, filterTrim, filterPrepend,
		filterAppend, filterDateparse, filterQuerystring:
		return true
	default:
		return false
	}
}

// applyFilters runs the filter chain left-to-right over the input string.
func applyFilters(in string, filters []Filter) (string, error) {
	out := in
	for _, f := range filters {
		v, err := applyFilter(out, f)
		if err != nil {
			return "", fmt.Errorf("filter %q: %w", f.Name, err)
		}
		out = v
	}
	return out, nil
}

func applyFilter(in string, f Filter) (string, error) {
	switch f.Name {
	case filterRegexp:
		return filterRegexpFn(in, f.Args)
	case filterReplace:
		return filterReplaceFn(in, f.Args)
	case filterTrim:
		return filterTrimFn(in, f.Args), nil
	case filterPrepend:
		return arg(f.Args, 0) + in, nil
	case filterAppend:
		return in + arg(f.Args, 0), nil
	case filterDateparse:
		return filterDateparseFn(in, f.Args)
	case filterQuerystring:
		return filterQuerystringFn(in, f.Args)
	default:
		return "", fmt.Errorf("unknown filter %q", f.Name)
	}
}

// regexp returns the first capture group of the first match, or the whole match
// if the pattern has no groups. No match yields "".
func filterRegexpFn(in string, args []string) (string, error) {
	if len(args) < 1 {
		return "", fmt.Errorf("regexp requires a pattern argument")
	}
	re, err := regexp.Compile(args[0])
	if err != nil {
		return "", fmt.Errorf("compile %q: %w", args[0], err)
	}
	m := re.FindStringSubmatch(in)
	if m == nil {
		return "", nil
	}
	if len(m) >= 2 {
		return m[1], nil
	}
	return m[0], nil
}

// replace performs a literal find/replace (args: from, to). With more than two
// args it applies successive pairs.
func filterReplaceFn(in string, args []string) (string, error) {
	if len(args) < 2 || len(args)%2 != 0 {
		return "", fmt.Errorf("replace requires pairs of (from,to) arguments")
	}
	out := in
	for i := 0; i+1 < len(args); i += 2 {
		out = strings.ReplaceAll(out, args[i], args[i+1])
	}
	return out, nil
}

// trim removes the cutset (arg 0) from both ends, or whitespace when no arg.
func filterTrimFn(in string, args []string) string {
	if len(args) >= 1 && args[0] != "" {
		return strings.Trim(in, args[0])
	}
	return strings.TrimSpace(in)
}

// dateparseLayouts covers the formats trackers expose in result tables. The
// RFC1123 family overlaps Torznab's parsePubDate; the rest are common on
// Russian/EU trackers.
var dateparseLayouts = []string{
	time.RFC1123Z,
	time.RFC1123,
	time.RFC822Z,
	time.RFC822,
	time.RFC3339,
	"2006-01-02 15:04:05",
	"2006-01-02 15:04",
	"2006-01-02",
	"02-01-2006 15:04",
	"02-01-2006",
	"02.01.2006 15:04",
	"02.01.2006",
	"02 Jan 2006",
	"02 Jan 06",
	"Jan 02, 2006",
	"01/02/2006",
}

// dateparse tries a series of layouts and returns an RFC3339 string. Extra args
// are treated as additional layouts to try first. Unparseable input yields "".
func filterDateparseFn(in string, args []string) (string, error) {
	in = strings.TrimSpace(in)
	if in == "" {
		return "", nil
	}
	layouts := append(append([]string{}, args...), dateparseLayouts...)
	for _, layout := range layouts {
		if t, err := time.Parse(layout, in); err == nil {
			return t.UTC().Format(time.RFC3339), nil
		}
	}
	return "", nil
}

// querystring extracts a query parameter (arg 0) from a URL-ish string. It also
// tolerates a bare "?a=b&c=d" fragment or an attribute that is itself a query.
func filterQuerystringFn(in string, args []string) (string, error) {
	if len(args) < 1 {
		return "", fmt.Errorf("querystring requires a parameter name")
	}
	param := args[0]
	raw := in
	if i := strings.IndexByte(raw, '?'); i >= 0 {
		raw = raw[i+1:]
	}
	if u, err := url.Parse(in); err == nil && u.RawQuery != "" {
		raw = u.RawQuery
	}
	values, err := url.ParseQuery(raw)
	if err != nil {
		return "", fmt.Errorf("parse querystring %q: %w", in, err)
	}
	return values.Get(param), nil
}

func arg(args []string, i int) string {
	if i < len(args) {
		return args[i]
	}
	return ""
}
