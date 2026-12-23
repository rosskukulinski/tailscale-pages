// Package scripts holds tests for the shell scripts in this directory.
package scripts

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// fakeRelease builds a release tarball for this host whose "binary" is a
// shell script printing `tspages <tag>`, plus its checksums.txt line.
func fakeRelease(t *testing.T, tag string) (name string, tgz []byte, sums string) {
	t.Helper()
	name = fmt.Sprintf("tspages_%s_%s_%s", strings.TrimPrefix(tag, "v"), runtime.GOOS, runtime.GOARCH)
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	bin := []byte("#!/bin/sh\necho tspages " + tag + "\n")
	tw.WriteHeader(&tar.Header{Name: name + "/", Typeflag: tar.TypeDir, Mode: 0o755})
	tw.WriteHeader(&tar.Header{Name: name + "/tspages", Mode: 0o755, Size: int64(len(bin))})
	tw.Write(bin)
	tw.Close()
	gz.Close()
	tgz = buf.Bytes()
	// Same shape as scripts/dist.sh's output: "<sum>  ./<file>".
	sums = fmt.Sprintf("%x  ./%s.tar.gz\n%064d  ./tspages_0_other_os.tar.gz\n", sha256.Sum256(tgz), name, 0)
	return name, tgz, sums
}

// releasesServer stands in for github.com/<repo>/releases: /latest
// redirects to /tag/<tag>, /download/<tag>/<file> serves the assets.
func releasesServer(t *testing.T, tag string, files map[string][]byte) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /latest", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/tag/"+tag, http.StatusFound)
	})
	mux.HandleFunc("GET /tag/{tag}", func(w http.ResponseWriter, r *http.Request) {})
	mux.HandleFunc("GET /download/{tag}/{file}", func(w http.ResponseWriter, r *http.Request) {
		b, ok := files[r.PathValue("file")]
		if r.PathValue("tag") != tag || !ok {
			http.NotFound(w, r)
			return
		}
		w.Write(b)
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return ts
}

func TestInstallScript(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("install.sh supports linux and darwin")
	}
	for _, bin := range []string{"sh", "curl", "tar"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not installed", bin)
		}
	}
	script, _ := filepath.Abs("install.sh")
	const tag = "v9.8.7"
	name, tgz, sums := fakeRelease(t, tag)
	files := map[string][]byte{name + ".tar.gz": tgz, "checksums.txt": []byte(sums)}
	ts := releasesServer(t, tag, files)

	runAt := func(ts *httptest.Server, env ...string) (string, string, error) {
		t.Helper()
		dir := filepath.Join(t.TempDir(), "bin") // install.sh creates it
		cmd := exec.Command("sh", script)
		cmd.Env = append(os.Environ(), append([]string{"TSPAGES_RELEASES=" + ts.URL, "TSPAGES_INSTALL_DIR=" + dir}, env...)...)
		out, err := cmd.CombinedOutput()
		return dir, string(out), err
	}
	run := func(env ...string) (string, string, error) { return runAt(ts, env...) }

	for _, version := range []string{"", tag, strings.TrimPrefix(tag, "v")} {
		dir, out, err := run("TSPAGES_VERSION=" + version)
		if err != nil {
			t.Fatalf("install.sh (version %q): %v\n%s", version, err, out)
		}
		got, err := exec.Command(filepath.Join(dir, "tspages"), "version").Output()
		if err != nil || strings.TrimSpace(string(got)) != "tspages "+tag {
			t.Fatalf("installed tspages version = %q, %v\n%s", got, err, out)
		}
		if !strings.Contains(out, "is not on your PATH") {
			t.Errorf("no PATH hint for an install dir off PATH:\n%s", out)
		}
	}

	// A tarball that doesn't match checksums.txt is never installed.
	tampered := releasesServer(t, tag, map[string][]byte{name + ".tar.gz": append(append([]byte{}, tgz...), 0), "checksums.txt": []byte(sums)})
	dir, out, err := runAt(tampered)
	if err == nil || !strings.Contains(out, "checksum mismatch") {
		t.Fatalf("tampered tarball: err = %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(dir, "tspages")); err == nil {
		t.Fatal("tampered tarball was installed")
	}

	// A release without this platform fails with a clear message.
	if _, out, err := run("TSPAGES_VERSION=v0.0.1"); err == nil || !strings.Contains(out, "download failed") {
		t.Fatalf("missing release: err = %v\n%s", err, out)
	}
}

func TestBrewFormula(t *testing.T) {
	sums := filepath.Join(t.TempDir(), "checksums.txt")
	var b strings.Builder
	want := map[string]string{}
	for i, p := range []string{"darwin_amd64", "darwin_arm64", "linux_amd64", "linux_arm64"} {
		s := strings.Repeat(fmt.Sprint(i+1), 64)
		want[p] = s
		fmt.Fprintf(&b, "%s  ./tspages_1.2.3_%s.tar.gz\n", s, p)
	}
	os.WriteFile(sums, []byte(b.String()), 0o644)

	out, err := exec.Command("sh", "brew-formula.sh", "v1.2.3", sums).CombinedOutput()
	if err != nil {
		t.Fatalf("brew-formula.sh: %v\n%s", err, out)
	}
	f := string(out)
	// No `version` line: brew audit --strict rejects it, as the URL has it.
	if !strings.Contains(f, "class Tspages < Formula") || strings.Contains(f, "\n  version ") {
		t.Fatalf("formula:\n%s", f)
	}
	// Each platform's url is followed by its own sum, inside the right block.
	for _, block := range []struct{ os, cpu, p string }{
		{"on_macos", "on_arm", "darwin_arm64"}, {"on_macos", "on_intel", "darwin_amd64"},
		{"on_linux", "on_arm", "linux_arm64"}, {"on_linux", "on_intel", "linux_amd64"},
	} {
		section := f[strings.Index(f, block.os):]
		section = section[strings.Index(section, block.cpu):]
		wantLines := fmt.Sprintf("url \"https://github.com/rosskukulinski/tspages/releases/download/v1.2.3/tspages_1.2.3_%s.tar.gz\"\n      sha256 \"%s\"", block.p, want[block.p])
		if !strings.HasPrefix(strings.TrimSpace(strings.TrimPrefix(section, block.cpu+" do")), wantLines) {
			t.Errorf("%s/%s block does not pin %s:\n%s", block.os, block.cpu, block.p, f)
		}
	}

	// A checksums.txt missing a platform, or a pre-release tag, is refused.
	os.WriteFile(sums, []byte(strings.SplitN(b.String(), "\n", 2)[1]), 0o644)
	if out, err := exec.Command("sh", "brew-formula.sh", "v1.2.3", sums).CombinedOutput(); err == nil {
		t.Fatalf("missing platform accepted:\n%s", out)
	}
	if out, err := exec.Command("sh", "brew-formula.sh", "v1.2.3-rc.1", sums).CombinedOutput(); err == nil {
		t.Fatalf("pre-release accepted:\n%s", out)
	}
}
