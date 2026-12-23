package server

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/rosskukulinski/tspages/internal/store"
)

func TestMatchAny(t *testing.T) {
	cases := []struct {
		patterns []string
		site     string
		want     bool
	}{
		{[]string{"*"}, "docs", true},
		{[]string{"docs"}, "docs", true},
		{[]string{"docs"}, "docs-pr-1", false},
		{[]string{"docs-pr-*"}, "docs-pr-12", true},
		{[]string{"docs-pr-*"}, "blog-pr-1", false},
		{nil, "docs", false},
	}
	for _, c := range cases {
		if got := matchAny(c.patterns, c.site); got != c.want {
			t.Errorf("matchAny(%v, %q) = %v, want %v", c.patterns, c.site, got, c.want)
		}
	}
}

func TestMetaFromHeaders(t *testing.T) {
	h := http.Header{}
	h.Set(hdrSourceURL, "https://github.com/o/r/")
	h.Set(hdrCommit, "ABCDEF1234567")
	h.Set(hdrRef, "refs/heads/main")
	h.Set(hdrRunURL, "javascript:alert(1)")
	m := metaFromHeaders(h)
	if m.SourceURL != "https://github.com/o/r" || m.Commit != "abcdef1234567" || m.Ref != "refs/heads/main" {
		t.Fatalf("unexpected meta %+v", m)
	}
	if m.RunURL != "" {
		t.Fatalf("unsafe run URL accepted: %q", m.RunURL)
	}

	// Userinfo would make a link that reads as GitHub's go to evil.example.
	h.Set(hdrSourceURL, "https://github.com@evil.example/o/r")
	h.Set(hdrRunURL, "https://github.com:x@evil.example/o/r/actions/runs/1")
	if m := metaFromHeaders(h); m.SourceURL != "" || m.RunURL != "" {
		t.Fatalf("URLs with userinfo accepted: %+v", m)
	}

	h.Set(hdrCommit, "not a sha")
	h.Set(hdrRef, "has space")
	if m := metaFromHeaders(h); m.Commit != "" || m.Ref != "" {
		t.Fatalf("malformed values accepted: %+v", m)
	}
}

func TestIndexTemplate(t *testing.T) {
	infos := []siteInfo{
		{Site: store.Site{Name: "docs", Deployment: "d1", UpdatedAt: time.Now(),
			Meta: &store.Meta{SourceURL: "https://github.com/o/r", Commit: "0123456789", Ref: "main", DeployedBy: "ci"}},
			URL: "https://docs.example.ts.net"},
		{Site: store.Site{Name: "plain", Deployment: "d2", UpdatedAt: time.Now()}},
		{Site: store.Site{Name: "pub", Deployment: "d3", UpdatedAt: time.Now(), Public: true},
			URL: "https://pub.example.ts.net", PublicLive: true},
		{Site: store.Site{Name: "pubdown", Deployment: "d4", UpdatedAt: time.Now(), Public: true},
			URL: "https://pubdown.example.ts.net"},
	}
	var b strings.Builder
	if err := indexTmpl.Execute(&b, infos); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, want := range []string{"https://github.com/o/r/commit/0123456789", ">0123456<", "plain (starting)", "<code>d2</code>", "<td>tailnet</td>", "<td><strong>public</strong></td>", "(Funnel down)"} {
		if !strings.Contains(out, want) {
			t.Errorf("index missing %q", want)
		}
	}
}
