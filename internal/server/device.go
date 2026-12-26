package server

import (
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"tailscale.com/tsnet"

	"github.com/rosskukulinski/tspages/internal/tsapi"
)

// deviceIDFile holds the node's device ID, relative to its state dir. It
// lets a site be deleted along with its device when its node isn't running.
const deviceIDFile = "tspages-device-id"

// recordDevice stores the device ID of the node whose state is in dir. An
// empty id (the node never registered, or can't tell) changes nothing.
func recordDevice(dir, id string) {
	if id == "" {
		return
	}
	if err := os.WriteFile(filepath.Join(dir, deviceIDFile), []byte(id+"\n"), 0o600); err != nil {
		log.Printf("[%s] recording the device ID: %v", filepath.Base(dir), err)
	}
}

// recordedDevice returns the ID recordDevice stored in dir, or "".
func recordedDevice(dir string) string {
	b, _ := os.ReadFile(filepath.Join(dir, deviceIDFile))
	return strings.TrimSpace(string(b))
}

// tsDeviceID asks ts for its device ID, or returns "" if it has none.
func tsDeviceID(ts *tsnet.Server) string {
	lc, err := ts.LocalClient()
	if err != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := lc.StatusWithoutPeers(ctx)
	if err != nil || st.Self == nil {
		return ""
	}
	return string(st.Self.ID)
}

// deleteDevice removes a deleted site's device from the tailnet. Logging a
// non-ephemeral node out only expires its key; the device, and its claim on
// the hostname, would stay. Without an OAuth client, or if the API call
// fails, the device is recorded as left behind for `tspages prune-devices`.
// Neither stops the site from being deleted.
func (s *Server) deleteDevice(site, hostname, id string) {
	if id == "" {
		log.Printf("site %s: its device ID isn't known; if the device %q is still on the tailnet, remove it in the admin console", site, hostname)
		return
	}
	left := leftDevice{ID: id, Site: site, Hostname: hostname, DeletedAt: time.Now().UTC()}
	if s.cfg.DeleteDevice == nil {
		left.Reason = "the server has no OAuth client"
		s.recordLeftBehind(left)
		log.Printf("site %s: device %s (%q) is left on the tailnet (no OAuth client); remove it with `tspages prune-devices`", site, id, hostname)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	switch err := s.cfg.DeleteDevice(ctx, id); {
	case errors.Is(err, tsapi.ErrNotFound):
		log.Printf("site %s: the Tailscale API has no device %s (%q); it is already gone, or the OAuth client is for another tailnet", site, id, hostname)
	case err != nil:
		left.Reason = err.Error()
		s.recordLeftBehind(left)
		log.Printf("site %s: device %s (%q) is left behind on the tailnet, remove it with `tspages prune-devices` or in the admin console: %v", site, id, hostname, err)
	default:
		log.Printf("site %s: removed device %s (%q) from the tailnet", site, id, hostname)
	}
}
