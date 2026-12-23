package server

import (
	"os"
	"path/filepath"
	"testing"
)

func writeACMEKey(t *testing.T, nodeDir, key string) {
	t.Helper()
	p := filepath.Join(nodeDir, acmeAccountKey)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(key), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readACMEKey(t *testing.T, nodeDir string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(nodeDir, acmeAccountKey))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestShareACMEAccountCopies(t *testing.T) {
	state := t.TempDir()
	control, site := filepath.Join(state, "pages"), filepath.Join(state, "docs")
	writeACMEKey(t, control, "control key")

	copied, err := shareACMEAccount(control, site)
	if err != nil || !copied {
		t.Fatalf("shareACMEAccount = %v, %v; want true, nil", copied, err)
	}
	if got := readACMEKey(t, site); got != "control key" {
		t.Errorf("site key = %q, want the control key", got)
	}

	fi, err := os.Stat(filepath.Join(site, acmeAccountKey))
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("key mode = %o, want 600", perm)
	}
	di, err := os.Stat(filepath.Join(site, "certs"))
	if err != nil {
		t.Fatal(err)
	}
	if perm := di.Mode().Perm(); perm != 0o700 {
		t.Errorf("certs dir mode = %o, want 700", perm)
	}
	entries, err := os.ReadDir(filepath.Join(site, "certs"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Errorf("certs dir has %d entries, want only the key: %v", len(entries), entries)
	}

	// Running again is a no-op.
	if copied, err := shareACMEAccount(control, site); err != nil || copied {
		t.Errorf("second shareACMEAccount = %v, %v; want false, nil", copied, err)
	}
}

func TestShareACMEAccountKeepsExistingKey(t *testing.T) {
	state := t.TempDir()
	control, site := filepath.Join(state, "pages"), filepath.Join(state, "docs")
	writeACMEKey(t, control, "control key")
	writeACMEKey(t, site, "site key")

	copied, err := shareACMEAccount(control, site)
	if err != nil || copied {
		t.Fatalf("shareACMEAccount = %v, %v; want false, nil", copied, err)
	}
	if got := readACMEKey(t, site); got != "site key" {
		t.Errorf("site key = %q, want it left alone", got)
	}
}

func TestShareACMEAccountNoControlKey(t *testing.T) {
	state := t.TempDir()
	control, site := filepath.Join(state, "pages"), filepath.Join(state, "docs")

	copied, err := shareACMEAccount(control, site)
	if err != nil || copied {
		t.Fatalf("shareACMEAccount = %v, %v; want false, nil", copied, err)
	}
	if _, err := os.Stat(site); !os.IsNotExist(err) {
		t.Errorf("site dir: %v; want it not created", err)
	}
}
