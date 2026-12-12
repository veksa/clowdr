package plugin

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/veksa/clowdr/pluginsdk"
	"golang.org/x/net/netutil"
)

// The host API: clowdrd listens on a socket of its own in each plugin's folder, next to the
// plugin's, so a call tells by the socket which plugin made it. What a plugin may call follows
// its capabilities.

// hostSocketName is the host API's socket in the plugin's folder (/run/clowdr/host.sock inside).
const hostSocketName = "host.sock"

// notifyPerMinute caps what one plugin sends through the notification bus.
const notifyPerMinute = 60

// hostAPI is the host API of one plugin.
type hostAPI struct {
	srv *http.Server

	mu     sync.Mutex
	window time.Time
	sent   int
}

// hostConns is how many connections to the host API one plugin may hold at once: its follows
// (maxFollows) and calls beside them. One past it waits for one to close.
const hostConns = 16

// listenHost starts the host API of plugin name on path, replacing one that ran.
func (h *Host) listenHost(name, path string) error {
	h.closeHost(name)
	os.Remove(path)
	l, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	// the plugin runs as whatever user its image says
	if err := os.Chmod(path, 0o666); err != nil {
		l.Close()
		return err
	}
	api := &hostAPI{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+pluginsdk.HostNotify, func(w http.ResponseWriter, r *http.Request) {
		if !h.allowed(w, name, pluginsdk.CapNotifySend) || !api.allow(w) {
			return
		}
		var n pluginsdk.Notification
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&n); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := h.fromPlugin(&n, name); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		h.Notify(n)
		w.WriteHeader(http.StatusAccepted)
	})
	mux.HandleFunc("POST "+pluginsdk.HostFetch, func(w http.ResponseWriter, r *http.Request) {
		if h.allowed(w, name, pluginsdk.CapSites) {
			h.serveFetch(w, r)
		}
	})
	h.serveLogs(mux, name)
	// a plugin holds at most hostConns connections, and one it leaves idle is closed: what
	// clowdrd keeps for its calls (goroutines, buffers, descriptors) is bounded, whatever it does
	api.srv = &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: time.Minute}
	go api.srv.Serve(netutil.LimitListener(l, hostConns))
	h.mu.Lock()
	if h.hosts == nil {
		h.hosts = map[string]*hostAPI{}
	}
	h.hosts[name] = api
	h.mu.Unlock()
	return nil
}

// fromPlugin checks notification n of plugin name and sets what the plugin does not choose
// (pluginsdk.Notification.SentBy). It may be about one of the projects or none, never the server
// itself, whose alerts are clowdrd's.
func (h *Host) fromPlugin(n *pluginsdk.Notification, name string) error {
	if n.Project != "" && (!projectStream(n.Project) || !h.projectExists(n.Project)) {
		return fmt.Errorf("no project %q", n.Project)
	}
	return n.SentBy(name, time.Now())
}

func (h *Host) closeHost(name string) {
	h.mu.Lock()
	api := h.hosts[name]
	delete(h.hosts, name)
	h.mu.Unlock()
	if api != nil {
		api.srv.Close()
	}
}

// allowed answers 403 unless plugin name runs with capability c.
func (h *Host) allowed(w http.ResponseWriter, name, c string) bool {
	in := h.instance(name)
	if in == nil || !has(in.manifest, c) {
		http.Error(w, "this plugin was not granted "+c, http.StatusForbidden)
		return false
	}
	return true
}

func (a *hostAPI) allow(w http.ResponseWriter) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if now := time.Now(); now.Sub(a.window) > time.Minute {
		a.window, a.sent = now, 0
	}
	if a.sent >= notifyPerMinute {
		http.Error(w, fmt.Sprintf("too many notifications: at most %d a minute", notifyPerMinute), http.StatusTooManyRequests)
		return false
	}
	a.sent++
	return true
}

// hostSocket is where the host API of plugin name listens: in its folder, or next to the socket
// of a developer plugin (<socket>.host).
func (h *Host) hostSocket(name string) string {
	if dev, ok := h.Dev[name]; ok {
		return dev + ".host"
	}
	return filepath.Join(h.runDir(), name, hostSocketName)
}
