package audit

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rosskukulinski/tailscale-pages/internal/store"
)

func TestReadMissingFile(t *testing.T) {
	l := New(filepath.Join(t.TempDir(), "audit.jsonl"))
	got, err := l.Read("", 10)
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("Read = %v, %v; want empty, nil", got, err)
	}
}

func TestAppendRead(t *testing.T) {
	l := New(filepath.Join(t.TempDir(), "audit.jsonl"))
	t0 := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	meta := &store.Meta{DeployedBy: "ci", SourceURL: "https://github.com/o/r", Commit: "0123456789"}
	entries := []Entry{
		{Time: t0, Action: ActionDeploy, Site: "docs", Deployment: "d1", By: "ci", Meta: meta},
		{Time: t0.Add(time.Minute), Action: ActionDeploy, Site: "blog", Deployment: "b1", By: "alice"},
		{Time: t0.Add(2 * time.Minute), Action: ActionDeploy, Site: "docs", Deployment: "d2", By: "ci"},
		{Time: t0.Add(3 * time.Minute), Action: ActionRollback, Site: "docs", Deployment: "d1", By: "bob", Meta: meta},
		{Time: t0.Add(4 * time.Minute), Action: ActionDelete, Site: "blog", Deployment: "b1", By: "alice"},
	}
	for _, e := range entries {
		if err := l.Append(e); err != nil {
			t.Fatal(err)
		}
	}

	all, err := l.Read("", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 5 || all[0].Action != ActionDelete || all[4].Deployment != "d1" {
		t.Fatalf("Read all: %+v", all)
	}
	if !all[4].Time.Equal(t0) || all[4].Meta == nil || all[4].Meta.CommitURL() != "https://github.com/o/r/commit/0123456789" {
		t.Fatalf("first entry did not round-trip: %+v", all[4])
	}

	docs, err := l.Read("docs", 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(docs) != 2 || docs[0].Action != ActionRollback || docs[1].Deployment != "d2" {
		t.Fatalf("Read docs limit 2: %+v", docs)
	}

	if got, _ := l.Read("nosuch", 10); len(got) != 0 {
		t.Fatalf("Read nosuch: %+v", got)
	}
}

func TestAppendSetsTime(t *testing.T) {
	l := New(filepath.Join(t.TempDir(), "audit.jsonl"))
	before := time.Now()
	if err := l.Append(Entry{Action: ActionDeploy, Site: "docs", By: "ci"}); err != nil {
		t.Fatal(err)
	}
	got, _ := l.Read("", 1)
	if len(got) != 1 || got[0].Time.Before(before.Add(-time.Second)) {
		t.Fatalf("time not set: %+v", got)
	}
}

func TestReadSkipsBadLines(t *testing.T) {
	p := filepath.Join(t.TempDir(), "audit.jsonl")
	l := New(p)
	if err := l.Append(Entry{Action: ActionDeploy, Site: "docs", Deployment: "d1", By: "ci"}); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("not json\n\n{}\n")
	f.WriteString(`{"time":"2026-01-01T00:00:00Z","action":"deploy","site":"docs","deployment":"d2","by":"ci"}`) // no trailing newline
	f.Close()

	got, err := l.Read("", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Deployment != "d2" || got[1].Deployment != "d1" {
		t.Fatalf("Read: %+v", got)
	}
}

// TestParallelAppends checks that concurrent appends never interleave or
// lose a line. Run with -race.
func TestParallelAppends(t *testing.T) {
	p := filepath.Join(t.TempDir(), "audit.jsonl")
	l := New(p)
	const workers, each = 16, 50
	// A long Meta makes a torn or interleaved write easy to spot.
	long := &store.Meta{Ref: strings.Repeat("r", 255), SourceURL: "https://example.com/" + strings.Repeat("s", 400)}
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range each {
				err := l.Append(Entry{Action: ActionDeploy, Site: fmt.Sprintf("site-%d", w), Deployment: fmt.Sprint(i), By: "ci", Meta: long})
				if err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	// Read while writing, too.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 20 {
			if _, err := l.Read("", 10); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	wg.Wait()

	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	seen := map[string]bool{}
	for sc.Scan() {
		var e Entry
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			t.Fatalf("corrupt line %q: %v", sc.Text(), err)
		}
		seen[e.Site+"/"+e.Deployment] = true
	}
	if len(seen) != workers*each {
		t.Fatalf("got %d distinct entries, want %d", len(seen), workers*each)
	}

	for w := range workers {
		got, err := l.Read(fmt.Sprintf("site-%d", w), 1000)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != each || got[0].Deployment != fmt.Sprint(each-1) || got[each-1].Deployment != "0" {
			t.Fatalf("site-%d: %d entries, newest %q, oldest %q", w, len(got), got[0].Deployment, got[len(got)-1].Deployment)
		}
	}
}
