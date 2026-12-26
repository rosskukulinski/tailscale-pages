// Package audit keeps an append-only log of the changes made to sites.
//
// The log is a JSON Lines file, one Entry per line, oldest first. It is never
// pruned or rewritten.
package audit

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"sync"
	"time"

	"github.com/rosskukulinski/tspages/internal/store"
)

// Actions recorded in the log.
const (
	ActionDeploy   = "deploy"
	ActionRollback = "rollback"
	ActionDelete   = "delete"

	ActionPublish   = "publish"   // site made public on Funnel
	ActionUnpublish = "unpublish" // site made tailnet-only again
)

// Entry is one successful change to a site.
type Entry struct {
	Time       time.Time   `json:"time"`
	Action     string      `json:"action"`
	Site       string      `json:"site"`
	Deployment string      `json:"deployment,omitempty"` // deployed, rolled back to, or live when deleted
	By         string      `json:"by"`
	Meta       *store.Meta `json:"meta,omitempty"`
}

// Log is an audit log file. Appends from one Log are serialized; use one
// Log per file.
type Log struct {
	path string
	mu   sync.Mutex
}

// New returns a Log backed by the file at path, which is created on the
// first Append.
func New(path string) *Log { return &Log{path: path} }

// Append writes e as one line. A zero e.Time is set to the current time.
func (l *Log) Append(e Entry) error {
	if e.Time.IsZero() {
		e.Time = time.Now().UTC()
	}
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	b = append(b, '\n')

	l.mu.Lock()
	defer l.mu.Unlock()
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	// One write per line, so a reader never sees half of one line glued to
	// another.
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// maxScan bounds how much of the file one read looks at, so a read costs the
// same however long the log gets. At a few hundred bytes per entry it is
// roughly 10,000 entries.
const maxScan = 4 << 20

// scanChunk is how much ReadFunc reads at a time.
const scanChunk = 64 << 10

// Read returns up to limit entries, newest first. A non-empty site keeps
// only that site's entries. Lines that don't parse, such as one torn by a
// crash mid-write, are skipped. A missing file is an empty log.
//
// Only the last maxScan bytes of the file are searched. truncated reports
// that the search stopped there with fewer than limit entries, so older ones
// may exist.
func (l *Log) Read(site string, limit int) (entries []Entry, truncated bool, err error) {
	return l.ReadFunc(func(e Entry) bool { return site == "" || e.Site == site }, limit)
}

// ReadFunc is Read for the entries keep reports true for: up to limit of
// them, newest first.
func (l *Log) ReadFunc(keep func(Entry) bool, limit int) (entries []Entry, truncated bool, err error) {
	out := []Entry{}
	if limit < 1 {
		return out, false, nil
	}
	f, err := os.Open(l.path)
	if errors.Is(err, fs.ErrNotExist) {
		return out, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, false, err
	}

	add := func(line []byte) {
		var e Entry
		if json.Unmarshal(line, &e) == nil && e.Action != "" && keep(e) {
			out = append(out, e)
		}
	}
	// Read chunks backwards from the end. rest is the part of the file from
	// pos on that isn't parsed yet: the end of a line that starts before pos.
	pos := fi.Size()
	stop := max(0, pos-maxScan)
	var rest []byte
	for pos > stop {
		n := min(scanChunk, pos-stop)
		buf := make([]byte, n, n+int64(len(rest)))
		if got, err := f.ReadAt(buf, pos-n); int64(got) < n {
			return nil, false, err
		}
		pos -= n
		rest = append(buf, rest...)
		for {
			i := bytes.LastIndexByte(rest, '\n')
			if i < 0 {
				break
			}
			add(rest[i+1:])
			if len(out) == limit {
				return out, false, nil
			}
			rest = rest[:i]
		}
	}
	if pos > 0 {
		return out, true, nil // rest is probably part of a line; drop it
	}
	add(rest)
	return out, false, nil
}
