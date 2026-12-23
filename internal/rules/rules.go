// Package rules parses a site's _headers and _redirects files and applies
// them to requests. The syntax is the subset of Cloudflare Pages' that
// needs no conditions and no proxying:
//
//	# _redirects: one rule per line, "from to [status]"
//	/old            /new
//	/blog/:year/*   /posts/:year/:splat   301
//	/app/*          /app/index.html       200
//
//	# _headers: a path pattern, then indented header lines
//	/*
//	  X-Frame-Options: DENY
//	/assets/*
//	  Cache-Control: public, max-age=3600
//	  ! X-Robots-Tag
//
// Patterns (redirect sources and _headers paths) match the request path
// exactly. ":name" matches one path segment (no "/"), and a single "*"
// matches anything, including "/" and nothing at all; in destinations and
// header values they are referenced as ":name" and ":splat".
//
// Redirects: the first matching rule in file order wins. 301, 302 (the
// default), 307 and 308 redirect, to a path on the site or to an http(s)
// URL; 200 serves the destination path from the site instead (a rewrite).
//
// Headers: every matching rule applies, in file order. A rule's "Name:
// value" replaces the server's default for that header; a later rule
// setting the same header appends its value, comma-separated. "! Name"
// removes the header, whether a default or set by an earlier rule.
package rules

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// File names, at the root of a deployment.
const (
	HeadersFile   = "_headers"
	RedirectsFile = "_redirects"
)

// Limits, mostly Cloudflare Pages' own.
const (
	MaxFileSize     = 1 << 20 // bytes, per file
	MaxRedirects    = 2100
	MaxHeaderRules  = 100
	MaxRedirectLine = 1000 // bytes
	MaxHeaderLine   = 2000 // bytes
	MaxPathLen      = 4096 // bytes of decoded request path; longer paths get 414
	maxReported     = 10   // syntax errors reported per deploy
)

// Rules are the parsed _headers and _redirects of one deployment. They are
// stored in its manifest; call Compile after decoding them. A nil *Rules
// has no rules.
type Rules struct {
	Redirects []Redirect   `json:"redirects,omitempty"`
	Headers   []HeaderRule `json:"headers,omitempty"`

	static map[string]int // redirect source -> index of its first rule, for sources without placeholders
}

// Redirect is one _redirects rule.
type Redirect struct {
	From   string `json:"from"`
	To     string `json:"to"`
	Status int    `json:"status"`

	pat *pattern
}

// HeaderRule is one _headers block: a path pattern and its header lines.
type HeaderRule struct {
	Path string     `json:"path"`
	Ops  []HeaderOp `json:"ops,omitempty"`

	pat *pattern
}

// HeaderOp sets (or with Unset, removes) one header.
type HeaderOp struct {
	Name  string `json:"name"`
	Value string `json:"value,omitempty"`
	Unset bool   `json:"unset,omitempty"`
}

// SyntaxError is a problem on one line of a rules file.
type SyntaxError struct {
	File string
	Line int
	Msg  string
}

func (e *SyntaxError) Error() string {
	if e.Line == 0 {
		return e.File + ": " + e.Msg
	}
	return fmt.Sprintf("%s line %d: %s", e.File, e.Line, e.Msg)
}

// Errors is the list of syntax errors found in a deployment's rules
// files. Only the first few are kept; Omitted counts the rest.
type Errors struct {
	List    []*SyntaxError
	Omitted int
}

func (e *Errors) Error() string {
	msgs := make([]string, 0, len(e.List)+1)
	for _, se := range e.List {
		msgs = append(msgs, se.Error())
	}
	if e.Omitted > 0 {
		msgs = append(msgs, fmt.Sprintf("(and %d more)", e.Omitted))
	}
	return strings.Join(msgs, "; ")
}

func (e *Errors) add(file string, line int, format string, args ...any) {
	if len(e.List) >= maxReported {
		e.Omitted++
		return
	}
	e.List = append(e.List, &SyntaxError{File: file, Line: line, Msg: fmt.Sprintf(format, args...)})
}

func (e *Errors) err() error {
	if len(e.List) == 0 {
		return nil
	}
	return e
}

// Load reads and parses _headers and _redirects at the root of fsys. It
// returns nil rules if neither file exists, and an *Errors listing every
// problem (up to a limit) if either is invalid.
func Load(fsys fs.FS) (*Rules, error) {
	var errs Errors
	r := &Rules{}
	if src, ok := readFile(fsys, RedirectsFile, &errs); ok {
		r.Redirects = parseRedirects(src, &errs)
	}
	if src, ok := readFile(fsys, HeadersFile, &errs); ok {
		r.Headers = parseHeaders(src, &errs)
	}
	if err := errs.err(); err != nil {
		return nil, err
	}
	if len(r.Redirects) == 0 && len(r.Headers) == 0 {
		return nil, nil
	}
	if err := r.Compile(); err != nil {
		return nil, err
	}
	return r, nil
}

// readFile reads name if it is a regular file within the size limit.
func readFile(fsys fs.FS, name string, errs *Errors) ([]byte, bool) {
	fi, err := fs.Stat(fsys, name)
	if err != nil || !fi.Mode().IsRegular() {
		return nil, false
	}
	if fi.Size() > MaxFileSize {
		errs.add(name, 0, "file is %d bytes; the limit is %d", fi.Size(), MaxFileSize)
		return nil, false
	}
	b, err := fs.ReadFile(fsys, name)
	if err != nil {
		errs.add(name, 0, "%v", err)
		return nil, false
	}
	return b, true
}

// ParseRedirects parses a _redirects file.
func ParseRedirects(src []byte) ([]Redirect, error) {
	var errs Errors
	rs := parseRedirects(src, &errs)
	return rs, errs.err()
}

// ParseHeaders parses a _headers file.
func ParseHeaders(src []byte) ([]HeaderRule, error) {
	var errs Errors
	hs := parseHeaders(src, &errs)
	return hs, errs.err()
}

// lines splits src into lines without their line endings or a leading BOM.
func lines(src []byte) []string {
	src = bytes.TrimPrefix(src, []byte("\xef\xbb\xbf"))
	ls := strings.Split(string(src), "\n")
	for i, l := range ls {
		ls[i] = strings.TrimSuffix(l, "\r")
	}
	return ls
}

var redirectStatuses = map[int]bool{200: true, 301: true, 302: true, 307: true, 308: true}

func parseRedirects(src []byte, errs *Errors) []Redirect {
	const file = RedirectsFile
	var out []Redirect
	for i, line := range lines(src) {
		n := i + 1
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if len(line) > MaxRedirectLine {
			errs.add(file, n, "line is longer than %d bytes", MaxRedirectLine)
			continue
		}
		f := strings.Fields(trimmed)
		if len(f) < 2 || len(f) > 3 {
			errs.add(file, n, `want "from to [status]", got %d fields`, len(f))
			continue
		}
		rd := Redirect{From: f[0], To: f[1], Status: http.StatusFound}
		if len(f) == 3 {
			code, err := strconv.Atoi(f[2])
			if err != nil || !redirectStatuses[code] {
				errs.add(file, n, "unsupported status %q (use 301, 302, 307, 308, or 200 for a rewrite)", f[2])
				continue
			}
			rd.Status = code
		}
		if msg := checkSource(rd.From); msg != "" {
			errs.add(file, n, "source %q: %s", rd.From, msg)
			continue
		}
		pat, err := compilePattern(rd.From)
		if err != nil {
			errs.add(file, n, "source %q: %v", rd.From, err)
			continue
		}
		if msg := checkDestination(rd.To, rd.Status); msg != "" {
			errs.add(file, n, "destination %q: %s", rd.To, msg)
			continue
		}
		rd.pat = pat
		if len(out) == MaxRedirects {
			errs.add(file, n, "more than %d redirects", MaxRedirects)
			break
		}
		out = append(out, rd)
	}
	return out
}

// checkSource returns what is wrong with a redirect source or _headers
// path, or "".
func checkSource(s string) string {
	switch {
	case strings.Contains(s, "://"):
		return "only paths are supported, not URLs; start it with /"
	case !strings.HasPrefix(s, "/"):
		return "must be a path starting with /"
	case strings.ContainsAny(s, "?#"):
		return "query strings and fragments can't be matched"
	}
	return ""
}

// checkDestination returns what is wrong with a redirect destination, or "".
func checkDestination(to string, status int) string {
	lower := strings.ToLower(to)
	switch {
	case strings.HasPrefix(to, "//") || strings.HasPrefix(to, `/\`):
		return "must be a path starting with a single / or an http(s):// URL"
	case strings.HasPrefix(to, "/"):
		return ""
	case strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://"):
		if status == http.StatusOK {
			return "a 200 rewrite must be a path on this site; proxying to other origins isn't supported"
		}
		rest := to[strings.Index(to, "://")+3:]
		host := rest
		if i := strings.IndexAny(rest, "/?#"); i >= 0 {
			host = rest[:i]
		}
		if host == "" {
			return "URL has no host"
		}
		if placeholderRE.MatchString(host) || strings.Contains(host, "*") {
			return "placeholders aren't allowed in the host"
		}
		if _, err := url.Parse(to); err != nil {
			return "not a valid URL"
		}
		return ""
	}
	return "must be a path starting with / or an http(s):// URL"
}

func parseHeaders(src []byte, errs *Errors) []HeaderRule {
	const file = HeadersFile
	var out []HeaderRule
	var cur *HeaderRule
	badPath := false // the path above was invalid, and already reported
	for i, line := range lines(src) {
		n := i + 1
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if len(line) > MaxHeaderLine {
			errs.add(file, n, "line is longer than %d bytes", MaxHeaderLine)
			continue
		}
		if line[0] != ' ' && line[0] != '\t' {
			// A path pattern starts a new rule.
			cur, badPath = nil, true
			if strings.ContainsAny(trimmed, " \t") {
				errs.add(file, n, "path %q contains spaces (indent header lines under their path)", trimmed)
				continue
			}
			if msg := checkSource(trimmed); msg != "" {
				errs.add(file, n, "path %q: %s", trimmed, msg)
				continue
			}
			pat, err := compilePattern(trimmed)
			if err != nil {
				errs.add(file, n, "path %q: %v", trimmed, err)
				continue
			}
			if len(out) == MaxHeaderRules {
				errs.add(file, n, "more than %d header rules", MaxHeaderRules)
				break
			}
			out = append(out, HeaderRule{Path: trimmed, pat: pat})
			cur, badPath = &out[len(out)-1], false
			continue
		}
		// An indented header line belongs to the rule above it.
		if cur == nil {
			if !badPath {
				errs.add(file, n, "header line without a path above it (paths start in the first column)")
			}
			continue
		}
		op, msg := parseHeaderLine(trimmed)
		if msg != "" {
			errs.add(file, n, "%s", msg)
			continue
		}
		cur.Ops = append(cur.Ops, op)
	}
	return out
}

// protectedHeaders describe the body's framing or the connection. The
// server sets them, and a wrong value would corrupt the response.
var protectedHeaders = map[string]bool{
	"Connection":        true,
	"Content-Encoding":  true,
	"Content-Length":    true,
	"Content-Range":     true,
	"Keep-Alive":        true,
	"Proxy-Connection":  true,
	"Te":                true,
	"Trailer":           true,
	"Transfer-Encoding": true,
	"Upgrade":           true,
}

func parseHeaderLine(s string) (HeaderOp, string) {
	if rest, ok := strings.CutPrefix(s, "!"); ok {
		name := strings.TrimSpace(rest)
		if msg := checkHeaderName(name); msg != "" {
			return HeaderOp{}, msg
		}
		return HeaderOp{Name: http.CanonicalHeaderKey(name), Unset: true}, ""
	}
	name, value, ok := strings.Cut(s, ":")
	if !ok {
		return HeaderOp{}, fmt.Sprintf(`want "Name: value" or "! Name", got %q`, s)
	}
	name, value = strings.TrimSpace(name), strings.TrimSpace(value)
	if msg := checkHeaderName(name); msg != "" {
		return HeaderOp{}, msg
	}
	if value == "" {
		return HeaderOp{}, fmt.Sprintf("header %s has no value (use \"! %s\" to remove it)", name, name)
	}
	for i := 0; i < len(value); i++ {
		if c := value[i]; (c < 0x20 && c != '\t') || c == 0x7f {
			return HeaderOp{}, fmt.Sprintf("header %s: value contains a control character", name)
		}
	}
	return HeaderOp{Name: http.CanonicalHeaderKey(name), Value: value}, ""
}

func checkHeaderName(name string) string {
	if name == "" {
		return "missing header name"
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0) {
			return fmt.Sprintf("invalid header name %q", name)
		}
	}
	if protectedHeaders[http.CanonicalHeaderKey(name)] {
		return fmt.Sprintf("header %s is set by the server and can't be changed", http.CanonicalHeaderKey(name))
	}
	return ""
}

// Compile prepares decoded rules for matching.
func (r *Rules) Compile() error {
	if r == nil {
		return nil
	}
	r.static = map[string]int{}
	for i := range r.Redirects {
		rd := &r.Redirects[i]
		p, err := compilePattern(rd.From)
		if err != nil {
			return fmt.Errorf("redirect %q: %w", rd.From, err)
		}
		rd.pat = p
		if p.re == nil {
			if _, ok := r.static[rd.From]; !ok {
				r.static[rd.From] = i
			}
		}
	}
	for i := range r.Headers {
		h := &r.Headers[i]
		p, err := compilePattern(h.Path)
		if err != nil {
			return fmt.Errorf("headers %q: %w", h.Path, err)
		}
		h.pat = p
	}
	return nil
}

// Target is where a matching redirect rule sends a request.
type Target struct {
	Status int
	// Location is the Location header for a redirect. For a 200 rewrite it
	// is the decoded path to serve instead, starting with /.
	Location string
}

// Redirect returns the target of the first redirect rule matching the
// request path p (decoded and cleaned). rawQuery is the request's query
// string, passed on to redirect destinations that have none of their own.
func (r *Rules) Redirect(p, rawQuery string) (Target, bool) {
	if r == nil || len(r.Redirects) == 0 {
		return Target{}, false
	}
	first := len(r.Redirects)
	if i, ok := r.static[p]; ok {
		first = i
	}
	var vals map[string]string
	for i := 0; i < first; i++ {
		if r.Redirects[i].pat.re == nil {
			continue
		}
		if v, ok := r.Redirects[i].pat.match(p); ok {
			first, vals = i, v
			break
		}
	}
	if first == len(r.Redirects) {
		return Target{}, false
	}
	rd := r.Redirects[first]
	to := substitute(rd.To, vals)
	if strings.HasPrefix(to, "/") {
		// A value starting with / must not turn the path into a
		// protocol-relative URL (//evil.example) that leaves the site.
		to = "/" + strings.TrimLeft(to, "/")
	}
	if rd.Status == http.StatusOK {
		pth := to
		if i := strings.IndexAny(pth, "?#"); i >= 0 {
			pth = pth[:i]
		}
		if u, err := url.PathUnescape(pth); err == nil {
			pth = u
		}
		return Target{Status: rd.Status, Location: pth}, true
	}
	if rawQuery != "" {
		base, frag, hasFrag := strings.Cut(to, "#")
		if !strings.Contains(base, "?") {
			to = base + "?" + rawQuery
			if hasFrag {
				to += "#" + frag
			}
		}
	}
	return Target{Status: rd.Status, Location: to}, true
}

// ApplyHeaders applies every _headers rule matching the request path p to h.
func (r *Rules) ApplyHeaders(h http.Header, p string) {
	if r == nil || len(r.Headers) == 0 {
		return
	}
	var set map[string]bool // headers set by an earlier rule
	for _, hr := range r.Headers {
		vals, ok := hr.pat.match(p)
		if !ok {
			continue
		}
		for _, op := range hr.Ops {
			if op.Unset {
				h.Del(op.Name)
				delete(set, op.Name)
				continue
			}
			v := substitute(op.Value, vals)
			if set[op.Name] {
				h.Set(op.Name, h.Get(op.Name)+", "+v)
				continue
			}
			h.Set(op.Name, v)
			if set == nil {
				set = map[string]bool{}
			}
			set[op.Name] = true
		}
	}
}

// placeholderRE matches a placeholder reference, ":name".
var (
	placeholderRE   = regexp.MustCompile(`:[A-Za-z]\w*`)
	placeholderAtRE = regexp.MustCompile(`^:[A-Za-z]\w*`)
)

// pattern matches request paths. re is nil for patterns without
// placeholders, which match by equality.
type pattern struct {
	src   string
	re    *regexp.Regexp
	names []string // capture group names in order; "splat" for *

	// lits are the literal pieces around the placeholders, one more than
	// len(names): lits[0] comes before the first placeholder and the last
	// after the last one (either may be ""). minLen is their total length
	// plus one byte per :name. match uses them to rule out most paths
	// without running re; they are nil when that check isn't safe.
	lits   []string
	minLen int
}

func compilePattern(s string) (*pattern, error) {
	p := &pattern{src: s}
	var b strings.Builder
	b.WriteString("(?s)^") // * matches newlines too: paths are decoded
	seen := map[string]bool{}
	lits := []string{""}
	for i := 0; i < len(s); {
		switch {
		case s[i] == '*':
			if seen["splat"] {
				return nil, errors.New("only one * is allowed")
			}
			seen["splat"] = true
			p.names = append(p.names, "splat")
			lits = append(lits, "")
			b.WriteString("(.*)")
			i++
		case s[i] == ':' && placeholderAtRE.MatchString(s[i:]):
			m := placeholderAtRE.FindString(s[i:])
			name := m[1:]
			if name == "splat" {
				return nil, errors.New(":splat is reserved; use * to match the rest of the path")
			}
			if seen[name] {
				return nil, fmt.Errorf("placeholder :%s is used twice", name)
			}
			seen[name] = true
			p.names = append(p.names, name)
			lits = append(lits, "")
			p.minLen++
			b.WriteString("([^/]+)")
			i += len(m)
		default:
			j := i + 1
			for j < len(s) && s[j] != '*' && s[j] != ':' {
				j++
			}
			b.WriteString(regexp.QuoteMeta(s[i:j]))
			lits[len(lits)-1] += s[i:j]
			p.minLen += j - i
			i = j
		}
	}
	if len(p.names) == 0 {
		return p, nil
	}
	// The regexp matches a literal U+FFFD against any invalid UTF-8 byte
	// in the path, which a byte comparison wouldn't, so such patterns
	// always run the regexp.
	if !strings.ContainsRune(s, utf8.RuneError) {
		p.lits = lits
	}
	b.WriteString("$")
	re, err := regexp.Compile(b.String())
	if err != nil {
		return nil, err
	}
	p.re = re
	return p, nil
}

func (p *pattern) match(s string) (map[string]string, bool) {
	if p.re == nil {
		return nil, s == p.src
	}
	if !p.mayMatch(s) {
		return nil, false
	}
	m := p.re.FindStringSubmatch(s)
	if m == nil {
		return nil, false
	}
	vals := make(map[string]string, len(p.names))
	for i, name := range p.names {
		vals[name] = m[i+1]
	}
	return vals, true
}

// mayMatch reports whether p's literal text is in s where p.re would need
// it: lits[0] at the start, the last piece at the end, and the pieces
// between them in order in between, with room for one byte per :name.
// It is a necessary condition only, and much cheaper than p.re on long
// paths when a placeholder comes before the text that rules them out.
func (p *pattern) mayMatch(s string) bool {
	if p.lits == nil {
		return true
	}
	if len(s) < p.minLen {
		return false
	}
	first, last := p.lits[0], p.lits[len(p.lits)-1]
	if !strings.HasPrefix(s, first) || !strings.HasSuffix(s, last) {
		return false
	}
	// minLen covers first and last, so they don't overlap.
	mid := s[len(first) : len(s)-len(last)]
	for _, lit := range p.lits[1 : len(p.lits)-1] {
		i := strings.Index(mid, lit)
		if i < 0 {
			return false
		}
		mid = mid[i+len(lit):]
	}
	return true
}

// substitute replaces references to the matched placeholders in tmpl.
// Values are percent-encoded as path text, so a value can't add a query
// string, fragment, control characters or a backslash to the result.
// References to names the pattern doesn't define are left as written.
func substitute(tmpl string, vals map[string]string) string {
	if len(vals) == 0 {
		return tmpl
	}
	return placeholderRE.ReplaceAllStringFunc(tmpl, func(ref string) string {
		v, ok := vals[ref[1:]]
		if !ok {
			return ref
		}
		return (&url.URL{Path: v}).EscapedPath()
	})
}
