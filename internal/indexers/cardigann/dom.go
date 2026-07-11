// SPDX-FileCopyrightText: 2026 PalinkaCore (tri3gubki@gmail.com)
//
// SPDX-License-Identifier: MIT

package cardigann

// This file provides a tiny jQuery-flavoured wrapper over golang.org/x/net/html
// so the rest of the engine can talk in CSS selectors without pulling in an
// external dependency.
//
// We deliberately do NOT implement the full CSS selector grammar — Cardigann
// tracker definitions only ever use a small, well-understood subset:
//
//   - type selectors:           tr, a, td
//   - class selectors:          .tCenter, .hl-tr
//   - id selectors:             #results
//   - attribute selectors:      [href], [class="foo"], [data-id]
//   - compound selectors:       tr.tCenter.hl-tr, a.gen[href]
//   - descendant combinators:   tr.tCenter td.row a
//   - structural pseudo:        td:nth-child(3), a:first-child
//
// Anything outside that subset is rejected at parse time so a bad definition
// fails loudly rather than silently matching nothing.

import (
	"fmt"
	"strconv"
	"strings"

	"golang.org/x/net/html"
)

// Selection mirrors goquery.Selection: an ordered set of matched nodes plus
// helpers to query within them and read text/attributes.
type Selection struct {
	nodes []*html.Node
}

// newDocument parses an HTML document into a root Selection.
func newDocument(root *html.Node) *Selection {
	return &Selection{nodes: []*html.Node{root}}
}

// Length reports how many nodes the selection holds.
func (s *Selection) Length() int { return len(s.nodes) }

// Find returns the descendants of every node in the selection that match the
// compiled selector, in document order, de-duplicated.
func (s *Selection) Find(selector string) *Selection {
	sel, err := compileSelector(selector)
	if err != nil {
		// A malformed selector matches nothing; the error surfaces earlier via
		// validateSelectors during definition load, so this is defensive only.
		return &Selection{}
	}
	return s.findCompiled(sel)
}

func (s *Selection) findCompiled(sel selector) *Selection {
	var out []*html.Node
	seen := make(map[*html.Node]struct{})
	for _, root := range s.nodes {
		for _, m := range sel.matchDescendants(root) {
			if _, ok := seen[m]; ok {
				continue
			}
			seen[m] = struct{}{}
			out = append(out, m)
		}
	}
	return &Selection{nodes: out}
}

// Each iterates the selection, handing each single-node sub-selection to fn.
func (s *Selection) Each(fn func(i int, sel *Selection)) {
	for i, n := range s.nodes {
		fn(i, &Selection{nodes: []*html.Node{n}})
	}
}

// First returns a selection holding only the first matched node (or empty).
func (s *Selection) First() *Selection {
	if len(s.nodes) == 0 {
		return &Selection{}
	}
	return &Selection{nodes: s.nodes[:1]}
}

// Text returns the concatenated text content of the first node (and all its
// descendants), with surrounding whitespace trimmed — matching goquery's Text
// semantics closely enough for field extraction.
func (s *Selection) Text() string {
	if len(s.nodes) == 0 {
		return ""
	}
	var b strings.Builder
	collectText(s.nodes[0], &b)
	return strings.TrimSpace(b.String())
}

// Attr returns the value of the named attribute on the first node and whether
// it was present.
func (s *Selection) Attr(name string) (string, bool) {
	if len(s.nodes) == 0 {
		return "", false
	}
	for _, a := range s.nodes[0].Attr {
		if a.Key == name {
			return a.Val, true
		}
	}
	return "", false
}

// AttrOr returns the named attribute value or def when absent.
func (s *Selection) AttrOr(name, def string) string {
	if v, ok := s.Attr(name); ok {
		return v
	}
	return def
}

func collectText(n *html.Node, b *strings.Builder) {
	if n.Type == html.TextNode {
		b.WriteString(n.Data)
		return
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		collectText(c, b)
	}
}

// --- selector compilation ---------------------------------------------------

// selector is a chain of compound selectors joined by descendant combinators,
// e.g. "tr.tCenter td.row a" → [tr.tCenter] [td.row] [a].
type selector struct {
	steps []compound
}

// compound is a single selector step: an optional tag plus zero or more
// constraints (class, id, attribute, pseudo) that must all hold.
type compound struct {
	tag          string // "" means any element
	classes      []string
	id           string
	attrs        []attrConstraint
	nthChild     int // 1-based from start; 0 means unconstrained
	nthLastChild int // 1-based from end; 0 means unconstrained
	firstChild   bool
}

type attrConstraint struct {
	key string
	val string // "" with has=false means presence-only
	op  string // "" (presence), "=" exact, "^=" prefix, "*=" substring, "$=" suffix
	has bool
}

// compileSelector parses a (restricted) CSS selector into a selector chain.
func compileSelector(input string) (selector, error) {
	input = strings.TrimSpace(input)
	if input == "" {
		return selector{}, fmt.Errorf("empty selector")
	}
	// Descendant combinator only (spaces). Child/sibling combinators are not
	// used by tracker definitions and are intentionally unsupported.
	parts := strings.Fields(input)
	steps := make([]compound, 0, len(parts))
	for _, p := range parts {
		c, err := compileCompound(p)
		if err != nil {
			return selector{}, err
		}
		steps = append(steps, c)
	}
	return selector{steps: steps}, nil
}

func compileCompound(input string) (compound, error) {
	var c compound
	i := 0
	// Optional leading tag name.
	for i < len(input) && isIdentRune(input[i]) {
		i++
	}
	if i > 0 {
		c.tag = strings.ToLower(input[:i])
	}
	for i < len(input) {
		switch input[i] {
		case '.':
			i++
			start := i
			for i < len(input) && isIdentRune(input[i]) {
				i++
			}
			if start == i {
				return compound{}, fmt.Errorf("empty class in %q", input)
			}
			c.classes = append(c.classes, input[start:i])
		case '#':
			i++
			start := i
			for i < len(input) && isIdentRune(input[i]) {
				i++
			}
			if start == i {
				return compound{}, fmt.Errorf("empty id in %q", input)
			}
			c.id = input[start:i]
		case '[':
			end := strings.IndexByte(input[i:], ']')
			if end < 0 {
				return compound{}, fmt.Errorf("unterminated attribute selector in %q", input)
			}
			ac, err := compileAttr(input[i+1 : i+end])
			if err != nil {
				return compound{}, err
			}
			c.attrs = append(c.attrs, ac)
			i += end + 1
		case ':':
			i++
			start := i
			for i < len(input) && (isIdentRune(input[i]) || input[i] == '-') {
				i++
			}
			pseudo := input[start:i]
			// Optional (...) argument.
			arg := ""
			if i < len(input) && input[i] == '(' {
				close := strings.IndexByte(input[i:], ')')
				if close < 0 {
					return compound{}, fmt.Errorf("unterminated pseudo arg in %q", input)
				}
				arg = strings.TrimSpace(input[i+1 : i+close])
				i += close + 1
			}
			switch pseudo {
			case "first-child":
				c.firstChild = true
			case "nth-child":
				n, err := strconv.Atoi(arg)
				if err != nil || n < 1 {
					return compound{}, fmt.Errorf("nth-child requires a positive integer, got %q", arg)
				}
				c.nthChild = n
			case "nth-last-child":
				n, err := strconv.Atoi(arg)
				if err != nil || n < 1 {
					return compound{}, fmt.Errorf("nth-last-child requires a positive integer, got %q", arg)
				}
				c.nthLastChild = n
			default:
				return compound{}, fmt.Errorf("unsupported pseudo-class :%s", pseudo)
			}
		default:
			return compound{}, fmt.Errorf("unexpected %q in selector %q", input[i], input)
		}
	}
	return c, nil
}

func compileAttr(body string) (attrConstraint, error) {
	body = strings.TrimSpace(body)
	if body == "" {
		return attrConstraint{}, fmt.Errorf("empty attribute selector")
	}
	// Operators: ^= (prefix), *= (substring), $= (suffix), = (exact). Check the
	// two-char operators before the bare '='.
	for _, op := range []string{"^=", "*=", "$="} {
		if i := strings.Index(body, op); i >= 0 {
			key := strings.TrimSpace(body[:i])
			val := strings.Trim(strings.TrimSpace(body[i+2:]), `"'`)
			return attrConstraint{key: key, val: val, op: op, has: true}, nil
		}
	}
	if eq := strings.IndexByte(body, '='); eq >= 0 {
		key := strings.TrimSpace(body[:eq])
		val := strings.TrimSpace(body[eq+1:])
		val = strings.Trim(val, `"'`)
		return attrConstraint{key: key, val: val, op: "=", has: true}, nil
	}
	return attrConstraint{key: body}, nil
}

func isIdentRune(b byte) bool {
	return b == '-' || b == '_' ||
		(b >= 'a' && b <= 'z') ||
		(b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9')
}

// --- matching ----------------------------------------------------------------

// matchDescendants returns all descendants of root matching the full chain.
func (s selector) matchDescendants(root *html.Node) []*html.Node {
	if len(s.steps) == 0 {
		return nil
	}
	// Candidates that match the final step, then verify ancestry up the chain.
	var out []*html.Node
	last := s.steps[len(s.steps)-1]
	walk(root, func(n *html.Node) {
		if n == root {
			return
		}
		if last.matches(n) && s.ancestryMatches(n, root) {
			out = append(out, n)
		}
	})
	return out
}

// ancestryMatches checks that node n satisfies the selector chain, i.e. each
// earlier step is matched by some ancestor in order. The final step is assumed
// already matched by the caller.
func (s selector) ancestryMatches(n, root *html.Node) bool {
	if len(s.steps) == 1 {
		return true
	}
	// Walk ancestors, greedily matching steps from second-to-last back to first.
	stepIdx := len(s.steps) - 2
	for p := n.Parent; p != nil; p = p.Parent {
		if stepIdx < 0 {
			break
		}
		if s.steps[stepIdx].matches(p) {
			stepIdx--
		}
		if p == root {
			break
		}
	}
	return stepIdx < 0
}

func (c compound) matches(n *html.Node) bool {
	if n.Type != html.ElementNode {
		return false
	}
	if c.tag != "" && n.Data != c.tag {
		return false
	}
	if c.id != "" && attrValue(n, "id") != c.id {
		return false
	}
	if len(c.classes) > 0 {
		have := classSet(n)
		for _, cl := range c.classes {
			if _, ok := have[cl]; !ok {
				return false
			}
		}
	}
	for _, ac := range c.attrs {
		v, present := attrLookup(n, ac.key)
		if !present {
			return false
		}
		if ac.has {
			switch ac.op {
			case "^=":
				if !strings.HasPrefix(v, ac.val) {
					return false
				}
			case "*=":
				if !strings.Contains(v, ac.val) {
					return false
				}
			case "$=":
				if !strings.HasSuffix(v, ac.val) {
					return false
				}
			default: // "=" exact
				if v != ac.val {
					return false
				}
			}
		}
	}
	if c.firstChild && !isFirstElementChild(n) {
		return false
	}
	if c.nthChild > 0 && elementIndex(n) != c.nthChild {
		return false
	}
	if c.nthLastChild > 0 && elementIndexFromEnd(n) != c.nthLastChild {
		return false
	}
	return true
}

// elementIndexFromEnd returns the 1-based position of n among its element
// siblings counting from the end (last element child = 1). 0 when orphaned.
func elementIndexFromEnd(n *html.Node) int {
	if n.Parent == nil {
		return 0
	}
	idx := 0
	for c := n.Parent.LastChild; c != nil; c = c.PrevSibling {
		if c.Type == html.ElementNode {
			idx++
			if c == n {
				return idx
			}
		}
	}
	return 0
}

func walk(n *html.Node, fn func(*html.Node)) {
	fn(n)
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		walk(c, fn)
	}
}

func attrValue(n *html.Node, key string) string {
	v, _ := attrLookup(n, key)
	return v
}

func attrLookup(n *html.Node, key string) (string, bool) {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val, true
		}
	}
	return "", false
}

func classSet(n *html.Node) map[string]struct{} {
	out := map[string]struct{}{}
	for _, cl := range strings.Fields(attrValue(n, "class")) {
		out[cl] = struct{}{}
	}
	return out
}

// elementIndex returns the 1-based position of n among its element siblings.
func elementIndex(n *html.Node) int {
	// Symmetric с isFirstElementChild: defensive guard на orphan-node.
	if n.Parent == nil {
		return 0
	}
	idx := 0
	for c := n.Parent.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.ElementNode {
			idx++
			if c == n {
				return idx
			}
		}
	}
	return idx
}

func isFirstElementChild(n *html.Node) bool {
	if n.Parent == nil {
		return false
	}
	for c := n.Parent.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.ElementNode {
			return c == n
		}
	}
	return false
}
