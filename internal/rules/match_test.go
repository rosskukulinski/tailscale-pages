package rules

import (
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"testing"
)

// TestPatternMatchLiterals covers the literal-text check match runs before
// the regexp (#43).
func TestPatternMatchLiterals(t *testing.T) {
	cases := []struct {
		pat, path string
		want      map[string]string // nil: no match
	}{
		// The path is shorter than the pattern's literals.
		{"/a*a", "/a", nil},
		{"/a*a", "/aa", map[string]string{"splat": ""}},
		{"/a*a", "/aba", map[string]string{"splat": "b"}},
		// Only a splat.
		{"/*", "/", map[string]string{"splat": ""}},
		{"/*", "/x/y", map[string]string{"splat": "x/y"}},
		{"/*", "", nil},
		{"/*", "x", nil},
		// Placeholders right after the leading slash and at the end.
		{"/:a/x/:b", "/p/x/q", map[string]string{"a": "p", "b": "q"}},
		{"/:a/x/:b", "/p/x/", nil},
		{"/:a/x/:b", "//x/q", nil},
		{"/:a/x/:b", "/x/q", nil},
		{"/:a/x/:b", "/p/y/q", nil},
		{"/:a/x/:b", "/p/x/q/r", nil},
		// A literal colon (":1" isn't a placeholder name).
		{"/a:1/*", "/a:1/z", map[string]string{"splat": "z"}},
		{"/a:1/*", "/a:1/", map[string]string{"splat": ""}},
		{"/a:1/*", "/a1/z", nil},
		// Middle pieces must appear in order, and can't overlap the ends.
		{"/*/x/:b", "/a/x/b", map[string]string{"splat": "a", "b": "b"}},
		{"/*/x/:b", "/x/b", nil},
		{"/*.old", "/a.old", map[string]string{"splat": "a"}},
		{"/*.old", "/.old", map[string]string{"splat": ""}},
		{"/*.old", "/a.ol", nil},
		{"/:a.old", "/.old", nil},
		{"/:a-:b-x", "/p-q-x", map[string]string{"a": "p", "b": "q"}},
		{"/:a-:b-x", "/p-x", nil},
		// U+FFFD in a pattern matches any invalid byte, as the regexp does.
		{"/�/*", "/\xff/z", map[string]string{"splat": "z"}},
		{"/:a�", "/p\xff", map[string]string{"a": "p"}},
	}
	for _, c := range cases {
		p, err := compilePattern(c.pat)
		if err != nil {
			t.Fatalf("%q: %v", c.pat, err)
		}
		got, ok := p.match(c.path)
		if !ok {
			got = nil
		}
		if ok != (c.want != nil) || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%q on %q: got %v %v, want %v", c.pat, c.path, got, ok, c.want)
		}
	}
}

// bareMatch is match without the literal check: the regexp alone.
func bareMatch(p *pattern, s string) (map[string]string, bool) {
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

// TestPatternMatchRandom checks that the literal check never changes what
// a pattern matches or captures, over random patterns and paths drawn
// from a small alphabet so that they often nearly match.
func TestPatternMatchRandom(t *testing.T) {
	n := 300000
	if testing.Short() {
		n = 20000
	}
	rng := rand.New(rand.NewSource(43))
	patPieces := []string{"/", "/", "a", "b", "ab", ".", ":", "-", "*", ":x", ":y", ":z", "�"}
	pathPieces := []string{"/", "/", "a", "b", "ab", ".", ":", "-", "x", "\n", "\xff", "�"}
	build := func(pieces []string, max int) string {
		var b strings.Builder
		b.WriteString("/")
		for k := rng.Intn(max); k > 0; k-- {
			b.WriteString(pieces[rng.Intn(len(pieces))])
		}
		return b.String()
	}
	tried, matched := 0, 0
	for tried < n {
		p, err := compilePattern(build(patPieces, 7))
		if err != nil || p.re == nil {
			continue
		}
		for k := 0; k < 10; k++ {
			s := build(pathPieces, 10)
			if k%2 == 0 {
				// Derive half the paths from the pattern itself.
				s = strings.NewReplacer("*", build(pathPieces, 3)[1:], ":x", "a", ":y", "b/", ":z", "").Replace(p.src)
			}
			tried++
			got, gotOK := p.match(s)
			want, wantOK := bareMatch(p, s)
			if gotOK != wantOK || !reflect.DeepEqual(got, want) {
				t.Fatalf("pattern %q path %q: match %v %v, regexp %v %v", p.src, s, got, gotOK, want, wantOK)
			}
			if wantOK {
				matched++
			}
		}
	}
	if matched < n/20 {
		t.Errorf("only %d of %d random cases matched; the test isn't exercising matches", matched, tried)
	}
}

// BenchmarkRedirectNoMatchLongPath runs the worst case from #43: 2,100
// rules whose literal text comes after a placeholder, against a 4,096-byte
// path (MaxPathLen) that matches none of them. "segment" is one long path
// segment; "slashes" is /a/a/a/...
func BenchmarkRedirectNoMatchLongPath(b *testing.B) {
	paths := map[string]string{
		"segment": "/" + strings.Repeat("a", MaxPathLen-1),
		"slashes": ("/" + strings.Repeat("a/", MaxPathLen/2))[:MaxPathLen],
	}
	for _, form := range []struct{ name, rule string }{
		{"splat", "/*.old%d /gone 301"},
		{"named", "/:a/old%d/:b /gone 301"},
	} {
		var src strings.Builder
		for i := 0; i < MaxRedirects; i++ {
			fmt.Fprintf(&src, form.rule+"\n", i)
		}
		rds, err := ParseRedirects([]byte(src.String()))
		if err != nil {
			b.Fatal(err)
		}
		r := &Rules{Redirects: rds}
		if err := r.Compile(); err != nil {
			b.Fatal(err)
		}
		for _, pname := range []string{"segment", "slashes"} {
			path := paths[pname]
			b.Run(form.name+"/"+pname, func(b *testing.B) {
				for i := 0; i < b.N; i++ {
					if _, ok := r.Redirect(path, ""); ok {
						b.Fatal("matched")
					}
				}
			})
		}
	}
}
