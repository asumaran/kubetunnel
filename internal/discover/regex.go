package discover

import (
	"encoding/json"
	"fmt"
	"regexp"
	"regexp/syntax"
	"strings"
)

// Istio hands uri.regex to Envoy's safe_regex, which must match the whole
// path (query string removed). A regex that is a literal followed by `.*`
// therefore matches exactly the paths that start with that literal: the
// same as an Istio `prefix:` match. Anchors change nothing under a full
// match, and capture groups around the literal or the tail do not matter.
//
// Accepted (literal L, after unescaping, must start with "/"):
//
//	^L(.*)$   L(.*)   ^L.*   ^\/a\/(b)(.*)
//
// Everything else (classes, alternation, optional groups, repeats inside the
// literal, case folding, no trailing `.*`) is not a prefix and stays manual.

// regexPrefix returns the plain-string prefix a full-match path regex is
// equivalent to.
func regexPrefix(expr string) (string, bool) {
	re, err := syntax.Parse(expr, syntax.Perl)
	if err != nil {
		return "", false
	}
	nodes := concatNodes(re)
	var lit strings.Builder
	i := 0
	if i < len(nodes) && (nodes[i].Op == syntax.OpBeginText || nodes[i].Op == syntax.OpBeginLine) {
		i++
	}
	for ; i < len(nodes); i++ {
		s, ok := literalOf(nodes[i])
		if !ok {
			break
		}
		lit.WriteString(s)
	}
	if i >= len(nodes) || !isAnyStar(nodes[i]) {
		return "", false
	}
	i++
	if i < len(nodes) && (nodes[i].Op == syntax.OpEndText || nodes[i].Op == syntax.OpEndLine) {
		i++
	}
	if i != len(nodes) {
		return "", false
	}
	p := lit.String()
	if !strings.HasPrefix(p, "/") {
		return "", false
	}
	return p, true
}

// concatNodes flattens the top-level concatenation.
func concatNodes(re *syntax.Regexp) []*syntax.Regexp {
	if re.Op == syntax.OpConcat {
		return re.Sub
	}
	return []*syntax.Regexp{re}
}

// literalOf returns the text a node matches when it is a case-sensitive
// literal, possibly wrapped in capture groups or split across a concat.
func literalOf(re *syntax.Regexp) (string, bool) {
	switch re.Op {
	case syntax.OpLiteral:
		if re.Flags&syntax.FoldCase != 0 {
			return "", false
		}
		return string(re.Rune), true
	case syntax.OpEmptyMatch:
		return "", true
	case syntax.OpCapture:
		return literalOf(re.Sub[0])
	case syntax.OpConcat:
		var b strings.Builder
		for _, s := range re.Sub {
			t, ok := literalOf(s)
			if !ok {
				return "", false
			}
			b.WriteString(t)
		}
		return b.String(), true
	}
	return "", false
}

// isAnyStar reports `.*` (or a capture of it): any rest of the path.
func isAnyStar(re *syntax.Regexp) bool {
	for re.Op == syntax.OpCapture {
		re = re.Sub[0]
	}
	return re.Op == syntax.OpStar && (re.Sub[0].Op == syntax.OpAnyCharNotNL || re.Sub[0].Op == syntax.OpAnyChar)
}

type regexRewrite struct {
	Match   string `json:"match"`
	Rewrite string `json:"rewrite"`
}

// regexStrip maps rewrite.uriRegexRewrite onto strip_prefix for a route
// whose requests all start with prefix. Envoy replaces every match of
// `match` in the path with `rewrite`. Three shapes have an exact equivalent:
//
//   - `^Q(.*)$` -> `\1` (or `/\1` when Q ends in "/"), where Q is the route
//     prefix (trailing slash aside): it drops Q, which is strip_prefix Q.
//   - `^/H(.*)$` -> `\1` where H is literals and classes that cannot match
//     "/" (e.g. `^/v[0-9]+[a-z]*(.*)$`) and, run on the route prefix, H
//     stops right before a "/" (or at its end): every routed path then
//     loses the same leading text, which is strip_prefix of that text.
//   - a `^`-anchored regex that provably cannot match any path starting
//     with the route prefix: the rewrite never fires, so nothing is
//     stripped (reported as a note).
//
// Anything else returns a reason and the route stays manual.
func regexStrip(prefix string, raw json.RawMessage) (strip string, noop bool, why string) {
	var rr regexRewrite
	if err := json.Unmarshal(raw, &rr); err != nil || rr.Match == "" {
		return "", false, "unreadable uriRegexRewrite"
	}
	re, err := syntax.Parse(rr.Match, syntax.Perl)
	if err != nil {
		return "", false, fmt.Sprintf("uriRegexRewrite match %q does not parse", rr.Match)
	}
	nodes := concatNodes(re)
	if len(nodes) == 0 || nodes[0].Op != syntax.OpBeginText {
		return "", false, fmt.Sprintf("uriRegexRewrite match %q is not anchored with ^ (Envoy replaces every match)", rr.Match)
	}
	np := normPrefix(prefix)
	if q, group, ok := stripShape(nodes); ok {
		ref := fmt.Sprintf(`\%d`, group)
		want := ref
		if strings.HasSuffix(q, "/") {
			want = "/" + ref
		}
		if normPrefix(q) == np && np != "" && rr.Rewrite == want {
			return np, false, ""
		}
	}
	if strip, ok := segmentStrip(rr, nodes, np); ok {
		return strip, false, ""
	}
	if np != "" && cannotMatchFrom(nodes[1:], np) {
		return "", true, ""
	}
	return "", false, fmt.Sprintf("the route rewrites the path with a regex (uriRegexRewrite %q -> %q)", rr.Match, rr.Rewrite)
}

// stripShape recognizes ^Q(.*)$ (the `.*` in a capture group) and returns
// Q and the capture index.
func stripShape(nodes []*syntax.Regexp) (string, int, bool) {
	var q strings.Builder
	i := 1
	for ; i < len(nodes); i++ {
		if nodes[i].Op == syntax.OpCapture {
			break
		}
		s, ok := literalOf(nodes[i])
		if !ok {
			return "", 0, false
		}
		q.WriteString(s)
	}
	if i >= len(nodes) || nodes[i].Op != syntax.OpCapture || !isAnyStar(nodes[i]) {
		return "", 0, false
	}
	group := nodes[i].Cap
	i++
	if i < len(nodes) && nodes[i].Op == syntax.OpEndText {
		i++
	}
	if i != len(nodes) || !strings.HasPrefix(q.String(), "/") {
		return "", 0, false
	}
	return q.String(), group, true
}

// cannotMatchFrom walks the anchored regex against p, the start every
// routed path shares, and reports whether some position contradicts it (a
// literal or class that p's character does not satisfy). It only proves
// "never"; anything it cannot read counts as "might match".
func cannotMatchFrom(nodes []*syntax.Regexp, p string) bool {
	rs := []rune(p)
	i := 0
	for _, n := range nodes {
		if i >= len(rs) {
			return false
		}
		switch n.Op {
		case syntax.OpLiteral:
			if n.Flags&syntax.FoldCase != 0 {
				return false
			}
			for _, r := range n.Rune {
				if i >= len(rs) {
					return false
				}
				if rs[i] != r {
					return true
				}
				i++
			}
		case syntax.OpCharClass:
			if !inClass(n.Rune, rs[i]) {
				return true
			}
			i++
		case syntax.OpPlus:
			// At least one char of the class: check the first, then stop
			// (how many it takes is not known).
			if n.Sub[0].Op == syntax.OpCharClass && !inClass(n.Sub[0].Rune, rs[i]) {
				return true
			}
			if n.Sub[0].Op == syntax.OpLiteral && len(n.Sub[0].Rune) == 1 && n.Sub[0].Flags&syntax.FoldCase == 0 && n.Sub[0].Rune[0] != rs[i] {
				return true
			}
			return false
		default:
			return false
		}
	}
	return false
}

func inClass(ranges []rune, r rune) bool {
	for j := 0; j+1 < len(ranges); j += 2 {
		if r >= ranges[j] && r <= ranges[j+1] {
			return true
		}
	}
	return false
}

// segmentStrip handles `^/H(.*)$` -> `\N` where nothing in H can match "/"
// after the leading one. H then cannot reach past the first "/" after
// position 0, so on every path that starts with np its match is decided by
// np alone: running the regex on np gives the text every routed path loses.
func segmentStrip(rr regexRewrite, nodes []*syntax.Regexp, np string) (string, bool) {
	if np == "" || len(nodes) < 3 {
		return "", false
	}
	end := len(nodes)
	if nodes[end-1].Op == syntax.OpEndText {
		end--
	}
	tail := nodes[end-1]
	if tail.Op != syntax.OpCapture || !isAnyStar(tail) || rr.Rewrite != fmt.Sprintf(`\%d`, tail.Cap) {
		return "", false
	}
	head := nodes[1 : end-1]
	if len(head) == 0 || head[0].Op != syntax.OpLiteral || len(head[0].Rune) == 0 || head[0].Rune[0] != '/' {
		return "", false
	}
	for i, n := range head {
		skip := 0
		if i == 0 {
			skip = 1 // the leading "/"
		}
		if !noSlash(n, skip) {
			return "", false
		}
	}
	re, err := regexp.Compile(rr.Match)
	if err != nil {
		return "", false
	}
	loc := re.FindStringSubmatchIndex(np)
	if loc == nil || len(loc) <= 2*tail.Cap {
		return "", false
	}
	g := loc[2*tail.Cap]
	if g <= 1 || (g < len(np) && np[g] != '/') {
		return "", false
	}
	return np[:g], true
}

// noSlash reports whether n is a case-sensitive literal, class or repeat
// of those that can never match "/" (skipping the first skip runes of a
// literal).
func noSlash(n *syntax.Regexp, skip int) bool {
	switch n.Op {
	case syntax.OpLiteral:
		if n.Flags&syntax.FoldCase != 0 {
			return false
		}
		for _, r := range n.Rune[skip:] {
			if r == '/' {
				return false
			}
		}
		return true
	case syntax.OpCharClass:
		return !inClass(n.Rune, '/')
	case syntax.OpPlus, syntax.OpStar, syntax.OpQuest, syntax.OpRepeat:
		return noSlash(n.Sub[0], 0)
	}
	return false
}
