package store

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"

	"github.com/rosskukulinski/tailscale-pages/internal/archive"
)

func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func pack(t *testing.T, dir string) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	if err := archive.Write(&buf, dir); err != nil {
		t.Fatal(err)
	}
	return &buf
}

func TestDeployRoundTripAndPrune(t *testing.T) {
	st := &Store{Root: t.TempDir(), Keep: 2}
	src := writeTree(t, map[string]string{"index.html": "hi", "a/b.css": "x", ".git/HEAD": "nope"})

	var ids []string
	for range 3 {
		id, err := st.Deploy("docs", pack(t, src), nil)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}

	cur, err := st.Current("docs")
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(cur) != ids[2] {
		t.Fatalf("current = %s, want %s", filepath.Base(cur), ids[2])
	}
	if b, _ := os.ReadFile(filepath.Join(cur, "a/b.css")); string(b) != "x" {
		t.Fatalf("a/b.css = %q", b)
	}
	if _, err := os.Stat(filepath.Join(cur, ".git")); !os.IsNotExist(err) {
		t.Fatal(".git was uploaded")
	}
	deps, _ := os.ReadDir(filepath.Join(st.Root, "sites/docs/deployments"))
	if len(deps) != 2 {
		t.Fatalf("kept %d deployments, want 2", len(deps))
	}

	sites, err := st.Sites()
	if err != nil || len(sites) != 1 || sites[0].Name != "docs" {
		t.Fatalf("Sites() = %v, %v", sites, err)
	}
}

func TestDeployMeta(t *testing.T) {
	st := &Store{Root: t.TempDir(), Keep: 1}
	src := writeTree(t, map[string]string{"index.html": "hi"})
	meta := &Meta{SourceURL: "https://github.com/o/r", Commit: "0123456789abcdef", Ref: "main"}
	first, err := st.Deploy("docs", pack(t, src), meta)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Deploy("docs", pack(t, src), meta); err != nil {
		t.Fatal(err)
	}
	sites, _ := st.Sites()
	if got := sites[0].Meta.CommitURL(); got != "https://github.com/o/r/commit/0123456789abcdef" {
		t.Fatalf("CommitURL = %q", got)
	}
	if got := sites[0].Meta.ShortCommit(); got != "0123456" {
		t.Fatalf("ShortCommit = %q", got)
	}
	if _, err := os.Stat(filepath.Join(st.Root, "sites/docs/deployments", first+".json")); !os.IsNotExist(err) {
		t.Fatal("pruned deployment's metadata was not removed")
	}
}

func TestDeployRequiresIndex(t *testing.T) {
	st := &Store{Root: t.TempDir()}
	if _, err := st.Deploy("docs", pack(t, writeTree(t, map[string]string{"dist/index.html": "hi"})), nil); err == nil {
		t.Fatal("expected error for missing root index.html")
	}
}

func TestExtractConfinesPaths(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, h := range []*tar.Header{
		{Name: "../../escape.html", Mode: 0o644, Size: 1, Typeflag: tar.TypeReg},
		{Name: "evil", Linkname: "/etc/passwd", Typeflag: tar.TypeSymlink},
		{Name: "index.html", Mode: 0o644, Size: 1, Typeflag: tar.TypeReg},
	} {
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Size > 0 {
			tw.Write([]byte("x"))
		}
	}
	tw.Close()
	gz.Close()

	root := t.TempDir()
	st := &Store{Root: filepath.Join(root, "store")}
	if _, err := st.Deploy("docs", &buf, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "escape.html")); !os.IsNotExist(err) {
		t.Fatal("path traversal escaped the deployment dir")
	}
	cur, _ := st.Current("docs")
	if _, err := os.Lstat(filepath.Join(cur, "evil")); !os.IsNotExist(err) {
		t.Fatal("symlink was extracted")
	}
}

func TestExtractSizeLimit(t *testing.T) {
	st := &Store{Root: t.TempDir(), MaxBytes: 10}
	src := writeTree(t, map[string]string{"index.html": "this is more than ten bytes"})
	if _, err := st.Deploy("docs", pack(t, src), nil); err == nil {
		t.Fatal("expected size limit error")
	}
}

func TestValidName(t *testing.T) {
	for name, want := range map[string]bool{
		"docs": true, "my-site": true, "a1": true,
		"": false, "-x": false, "x-": false, "UPPER": false, "a.b": false, "../x": false,
	} {
		if got := ValidName(name); got != want {
			t.Errorf("ValidName(%q) = %v, want %v", name, got, want)
		}
	}
}
