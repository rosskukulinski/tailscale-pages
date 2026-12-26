package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func deployErr(t *testing.T, st *Store, name string) error {
	t.Helper()
	_, err := st.Deploy(name, pack(t, writeTree(t, map[string]string{"index.html": "hi"})), nil)
	return err
}

// admitErr admits a deploy of name and releases it at once.
func admitErr(t *testing.T, st *Store, name string) error {
	t.Helper()
	release, err := st.Admit(t.Context(), name)
	if err == nil {
		release()
	}
	return err
}

func TestMaxSites(t *testing.T) {
	st := &Store{Root: t.TempDir(), MaxSites: 2}
	// A failed first deploy leaves a directory behind, which isn't a site.
	if _, err := st.Deploy("broken", strings.NewReader("not gzip"), nil); err == nil {
		t.Fatal("deployed a broken upload")
	}
	// Nor is a hand-made directory that Sites doesn't list.
	stray := filepath.Join(st.Root, "sites", "Not_A_Site")
	if err := errors.Join(os.MkdirAll(stray, 0o755), os.Symlink("deployments/x", filepath.Join(stray, "current"))); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "b"} {
		if err := admitErr(t, st, name); err != nil {
			t.Fatal(err)
		}
		if err := deployErr(t, st, name); err != nil {
			t.Fatal(err)
		}
	}

	err := admitErr(t, st, "c")
	if !errors.Is(err, ErrSiteLimit) || !strings.Contains(err.Error(), "2 sites") || !strings.Contains(err.Error(), "-max-sites") {
		t.Fatalf("Admit of a third site = %v, want ErrSiteLimit naming the limit and flag", err)
	}
	if _, err := os.Stat(filepath.Join(st.Root, "sites/c")); !os.IsNotExist(err) {
		t.Fatalf("a refused site left a directory: %v", err)
	}
	if err := deployErr(t, st, "c"); !errors.Is(err, ErrSiteLimit) {
		t.Fatalf("Deploy of a third site = %v, want ErrSiteLimit", err)
	}

	// Existing sites still deploy, even past a limit that was lowered.
	st.MaxSites = 1
	if err := errors.Join(admitErr(t, st, "a"), deployErr(t, st, "a")); err != nil {
		t.Fatalf("existing site: %v", err)
	}

	// Deleting makes room.
	st.MaxSites = 2
	if err := st.Delete("b"); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(admitErr(t, st, "c"), deployErr(t, st, "c")); err != nil {
		t.Fatalf("after a delete: %v", err)
	}

	// 0 is no limit.
	st.MaxSites = 0
	if err := errors.Join(admitErr(t, st, "d"), deployErr(t, st, "d")); err != nil {
		t.Fatalf("no limit: %v", err)
	}
}

// Deploys of new sites that were all admitted under the limit can't exceed
// it together.
func TestMaxSitesConcurrent(t *testing.T) {
	const workers, limit = 4, 2
	st := &Store{Root: t.TempDir(), MaxSites: limit}
	src := writeTree(t, map[string]string{"index.html": "hi"})
	arrived, proceed := make(chan struct{}, workers), make(chan struct{})
	st.afterExtract = func() { arrived <- struct{}{}; <-proceed }
	errs := make(chan error, workers)
	for i := range workers {
		body := bytes.NewReader(pack(t, src).Bytes())
		go func() {
			name := fmt.Sprintf("s%d", i)
			release, err := st.Admit(context.Background(), name)
			if err != nil {
				errs <- err
				arrived <- struct{}{}
				return
			}
			defer release()
			_, err = st.Deploy(name, body, nil)
			errs <- err
		}()
	}
	for range workers {
		<-arrived
	}
	close(proceed)
	refused := 0
	for range workers {
		if err := <-errs; errors.Is(err, ErrSiteLimit) {
			refused++
		} else if err != nil {
			t.Fatal(err)
		}
	}
	sites, err := st.Sites()
	if err != nil || len(sites) != limit || refused != workers-limit {
		t.Fatalf("%d sites, %d refused, %v; want %d, %d", len(sites), refused, err, limit, workers-limit)
	}
}

func TestAdmitLimitsParallelDeploys(t *testing.T) {
	st := &Store{Root: t.TempDir(), MaxSites: 1}
	var releases []func()
	for range maxParallelDeploys {
		release, err := st.Admit(t.Context(), "docs")
		if err != nil {
			t.Fatal(err)
		}
		releases = append(releases, release)
	}

	// All slots taken: the next deploy waits until its context ends.
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := st.Admit(ctx, "docs"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Admit with every slot taken = %v, want DeadlineExceeded", err)
	}

	// One that waits gets the next free slot, but is refused if the last
	// free site went meanwhile.
	waiting := make(chan error, 1)
	go func() { waiting <- admitErr(t, st, "blog") }()
	select {
	case err := <-waiting:
		t.Fatalf("Admit = %v with every slot taken, want it to wait", err)
	case <-time.After(20 * time.Millisecond):
	}
	if err := deployErr(t, st, "docs"); err != nil {
		t.Fatal(err)
	}
	releases[0]()
	if err := <-waiting; !errors.Is(err, ErrSiteLimit) {
		t.Fatalf("Admit after the last site went = %v, want ErrSiteLimit", err)
	}

	// The refused deploy gave its slot back.
	if err := admitErr(t, st, "docs"); err != nil {
		t.Fatal(err)
	}
}
