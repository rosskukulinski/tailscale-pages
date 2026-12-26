package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// leftBehindFile, in the state dir, lists the devices of deleted sites that
// are still on the tailnet: the server has no OAuth client to remove them,
// or the API call failed. `tspages prune-devices`, run by an admin with
// their own Tailscale credential, removes exactly these devices and then
// asks the server to forget them. The name can't be a node's state dir:
// hostnames have no dots.
const leftBehindFile = "left-behind-devices.json"

// leftDevice is one entry of leftBehindFile, and of GET
// /api/left-behind-devices.
type leftDevice struct {
	ID        string    `json:"id"`       // node ID in the Tailscale API
	Site      string    `json:"site"`     // the deleted site
	Hostname  string    `json:"hostname"` // the device's hostname on the tailnet
	DeletedAt time.Time `json:"deleted_at"`
	Reason    string    `json:"reason"` // why the server didn't remove it
}

func (s *Server) leftBehindPath() string {
	return filepath.Join(s.cfg.StateDir, leftBehindFile)
}

// leftBehind returns the recorded devices. Call with s.leftMu held.
func (s *Server) leftBehind() ([]leftDevice, error) {
	b, err := os.ReadFile(s.leftBehindPath())
	if errors.Is(err, fs.ErrNotExist) {
		return []leftDevice{}, nil
	} else if err != nil {
		return nil, err
	}
	var ds []leftDevice
	if err := json.Unmarshal(b, &ds); err != nil {
		return nil, fmt.Errorf("%s: %w", leftBehindFile, err)
	}
	return ds, nil
}

// writeLeftBehind replaces the file atomically. Call with s.leftMu held.
func (s *Server) writeLeftBehind(ds []leftDevice) error {
	b, err := json.MarshalIndent(ds, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.leftBehindPath() + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.leftBehindPath())
}

// recordLeftBehind adds a deleted site's device to the file. A failure is
// only logged: the site is deleted either way, and the log names the device.
func (s *Server) recordLeftBehind(d leftDevice) {
	s.leftMu.Lock()
	defer s.leftMu.Unlock()
	ds, err := s.leftBehind()
	if err == nil {
		ds = slices.DeleteFunc(ds, func(o leftDevice) bool { return o.ID == d.ID })
		err = s.writeLeftBehind(append(ds, d))
	}
	if err != nil {
		log.Printf("site %s: recording left-behind device %s: %v", d.Site, d.ID, err)
	}
}

// handleLeftBehind lists the left-behind devices of the sites the caller
// may deploy (and so could have deleted).
func (s *Server) handleLeftBehind(w http.ResponseWriter, r *http.Request) {
	id, err := s.identify(r)
	if err != nil {
		writeError(w, http.StatusForbidden, err)
		return
	}
	s.leftMu.Lock()
	ds, err := s.leftBehind()
	s.leftMu.Unlock()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	ds = slices.DeleteFunc(ds, func(d leftDevice) bool { return !s.mayDeploy(id, d.Site) })
	writeJSON(w, http.StatusOK, ds)
}

// handleForgetLeftBehind drops a device from the list, once the caller has
// removed it from the tailnet. It never touches the tailnet itself.
func (s *Server) handleForgetLeftBehind(w http.ResponseWriter, r *http.Request) {
	devID := r.PathValue("id")
	s.leftMu.Lock()
	defer s.leftMu.Unlock()
	ds, err := s.leftBehind()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	i := slices.IndexFunc(ds, func(d leftDevice) bool { return d.ID == devID })
	if i < 0 {
		writeError(w, http.StatusNotFound, fmt.Errorf("no left-behind device %q", devID))
		return
	}
	who, err := s.authorize(r, "forget-device", ds[i].Site)
	if err != nil {
		writeError(w, http.StatusForbidden, err)
		return
	}
	d := ds[i]
	if err := s.writeLeftBehind(slices.Delete(ds, i, i+1)); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	log.Printf("site %s: forgot left-behind device %s (%q) by=%s", d.Site, d.ID, d.Hostname, who)
	w.WriteHeader(http.StatusNoContent)
}
