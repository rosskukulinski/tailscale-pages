// Package audit keeps an append-only log of the changes made to sites.
//
// The log is a JSON Lines file, one Entry per line, oldest first. It is never
// pruned or rewritten.
package audit

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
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

// Read returns up to limit entries, newest first. A non-empty site keeps
// only that site's entries. Lines that don't parse, such as one torn by a
// crash mid-write, are skipped. A missing file is an empty log.
func (l *Log) Read(site string, limit int) ([]Entry, error) {
	return l.ReadFunc(func(e Entry) bool { return site == "" || e.Site == site }, limit)
}

// ReadFunc is Read for the entries keep reports true for: up to limit of
// them, newest first.
func (l *Log) ReadFunc(keep func(Entry) bool, limit int) ([]Entry, error) {
	if limit < 1 {
		return []Entry{}, nil
	}
	f, err := os.Open(l.path)
	if errors.Is(err, fs.ErrNotExist) {
		return []Entry{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()

	// Keep the last limit matches in a ring, so memory is bounded by limit
	// however long the file grows.
	ring := make([]Entry, 0, min(limit, 1024))
	next := 0
	br := bufio.NewReader(f)
	for {
		line, err := br.ReadBytes('\n')
		if errors.Is(err, io.EOF) && len(line) == 0 {
			break
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		var e Entry
		if json.Unmarshal(line, &e) != nil || e.Action == "" {
			continue
		}
		if !keep(e) {
			continue
		}
		if len(ring) < limit {
			ring = append(ring, e)
			continue
		}
		ring[next] = e
		next = (next + 1) % limit
	}

	out := make([]Entry, 0, len(ring))
	for i := len(ring) - 1; i >= 0; i-- {
		out = append(out, ring[(next+i)%len(ring)])
	}
	return out, nil
}
