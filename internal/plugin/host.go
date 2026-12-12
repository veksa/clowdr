package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"syscall"
	"time"

	"github.com/veksa/clowdr/internal/release"
	"github.com/veksa/clowdr/internal/runtime"
	"github.com/veksa/clowdr/internal/spec"
	"github.com/veksa/clowdr/internal/store"

	"github.com/veksa/clowdr/pluginsdk"
)

// Docker is what the host needs of the container runtime.
type Docker interface {
	ImageInspect(ctx context.Context, ref string) (runtime.ImageInspect, error)
	ImagePull(ctx context.Context, ref string) error
	ImageLoad(ctx context.Context, archive io.Reader) error
	ImageRemove(ctx context.Context, ref string) error
	ContainerCreate(ctx context.Context, c runtime.ContainerConfig) (string, error)
	ContainerStart(ctx context.Context, id string) error
	ContainerStop(ctx context.Context, id string, grace time.Duration) error
	ContainerRemove(ctx context.Context, id string) error
	ContainerInspect(ctx context.Context, id string) (runtime.ContainerInspect, error)
	ContainerLogs(ctx context.Context, id string, follow bool, tail string, since time.Time) (io.ReadCloser, error)
	VolumeEnsure(ctx context.Context, name string, labels map[string]string) error
	VolumeRemove(ctx context.Context, name string) error
	VolumeInspect(ctx context.Context, name string) (runtime.Volume, error)
}

// Store is what the host keeps: the installed plugins, and the projects it tells them about.
type Store interface {
	Plugin(name string) (store.Plugin, error)
	Plugins() ([]store.Plugin, error)
	PutPlugin(p store.Plugin) error
	DeletePlugin(name string) error
	LogPlugin(e store.PluginEvent) error
	PluginLog(name string, n int) ([]store.PluginEvent, error)
	QueuePluginEvent(name string, body []byte) error
	PluginEventQueue(name string) (bodies [][]byte, done func(i int) error, err error)
	Projects() ([]store.Project, error)
	Services(project string) ([]store.Service, error)
}

// Limits are the per-container limits of platform.yml.
type Limits struct {
	Pids int64
	CPUs float64
}

const (
	// DefaultRunDir holds one folder per plugin (dirs.go), only root's.
	DefaultRunDir = "/run/clowdr-plugins"
	// socketName is the socket a plugin serves on, in the folder it may write.
	socketName = "plugin.sock"
	// socketInside is where the plugin finds its folder, read-only, with the host API's socket;
	// sockInside, in it, is the folder it writes its own socket to.
	socketInside = "/run/clowdr"
	sockInside   = socketInside + "/" + sockDirName
	// dataInside is where a plugin's volume is mounted.
	dataInside = "/data"
	// startWait is how long a started plugin has to answer its manifest.
	startWait = 30 * time.Second
	// stopGrace is how long a plugin has to exit after SIGTERM.
	stopGrace = 10 * time.Second
)

// containerName is the container of plugin name.
func containerName(name string) string { return "clowdr-plugin-" + name }

// VolumeName is the data volume of plugin name.
func VolumeName(name string) string { return "clowdr-plugin-" + name }

// pluginLabels mark the container and the volume of plugin name.
func pluginLabels(name string) map[string]string {
	return map[string]string{runtime.LabelManaged: "1", runtime.LabelRole: runtime.RolePlugin, runtime.LabelPlugin: name}
}

// ImageRepo is the repository of the server's registry that holds private plugin images:
// clowdr.local/plugin/<name>. No project can be called "plugin".
const ImageRepo = "plugin"

// Host installs, runs and removes plugins, and passes them their requests and events.
type Host struct {
	Docker Docker
	Store  Store
	Log    *slog.Logger
	// RunDir holds the plugins' sockets; DefaultRunDir when empty.
	RunDir string
	// Limits returns the container limits of platform.yml; nil = none.
	Limits func() Limits
	// Dev maps a plugin name to a socket a developer runs it on (clowdrd --plugin-dev): no
	// container, every capability granted.
	Dev map[string]string
	// Wait is how long a started plugin has to answer; startWait when zero (tests shorten it).
	Wait time.Duration
	// Version is clowdrd's, which the official plugins follow.
	Version string
	// Releases is where the official plugins' binaries are downloaded from; clowdr's GitHub
	// releases when zero (build.go).
	Releases release.Source
	// BinDir holds the official plugins' binaries of a clowdrd that is not a release;
	// defaultBinDir when empty.
	BinDir string
	// TempDir is where official plugins' binaries are downloaded to build their images: on the
	// disk, not /tmp (often a small tmpfs, or noexec), and only root's. The system's when empty.
	TempDir string

	mu      sync.Mutex
	running map[string]*instance
	// installing serialises installs and removals: one at a time on a small server.
	installing sync.Mutex
	// failedTag is, per official plugin, the version its upgrade with clowdrd failed to: the
	// hourly round does not try it again (each try stops the plugin), a restart of clowdrd or
	// clowctl plugin upgrade does.
	failedTag map[string]string
	// waiting are notifications that came while the plugins that deliver them were not up yet
	// (clowdrd starting, one restarting): the first that comes up gets them.
	waiting []pluginsdk.Notification
	// draining are the plugins whose queued project events a goroutine posts now (drain); true
	// has it look at the queue again once through.
	draining map[string]bool
	// inFlight holds a place for each notification on its way.
	inFlight chan struct{}
	// Alert tells the admin what went wrong with a plugin while nobody was asking (clowctl
	// events, and a notification): one that did not start, upgrade with clowdrd, or install as
	// platform.yml declares it. nil drops it; the log has it all the same.
	Alert func(ctx context.Context, text string)
	// Domain is the server's domain, for pluginsdk.EnvDomain.
	Domain func() string
	// SitesHTTP and SitesHTTPS are where nginx listens, for the host API's fetch; "" is
	// 127.0.0.1:80 and :443.
	SitesHTTP, SitesHTTPS string
	// Streams are the projects' log streams, for logs:read and logs:write; nil answers 501.
	Streams Streams
	// hosts are the host APIs of the plugins, by name.
	hosts map[string]*hostAPI
	// followers are the open follow calls of the host API (logs.go).
	followers []*follower
}

// instance is a plugin that answered its manifest.
type instance struct {
	manifest pluginsdk.Manifest
	socket   string
	client   *http.Client

	// a plugin OnDemand sleeps when idle (sleep.go); waking is held while one call wakes it, so
	// the others wait for that wake and status does not
	waking sync.Mutex
	mu     sync.Mutex
	asleep bool
	active int       // calls in progress
	used   time.Time // when the last call ended
	// problems are what it said was wrong before it went to sleep (status.go)
	problems []pluginsdk.Problem
}

func (h *Host) runDir() string {
	if h.RunDir != "" {
		return h.RunDir
	}
	return DefaultRunDir
}

func (h *Host) socket(name string) string {
	if s, ok := h.Dev[name]; ok {
		return s
	}
	return filepath.Join(h.runDir(), name, sockDirName, socketName)
}

func (h *Host) wait() time.Duration {
	if h.Wait > 0 {
		return h.Wait
	}
	return startWait
}

func (h *Host) install(ctx context.Context, p store.Plugin) (pluginsdk.Manifest, error) {
	if !spec.ValidName(p.Name) {
		return pluginsdk.Manifest{}, fmt.Errorf("invalid plugin name %q", p.Name)
	}
	if _, dev := h.Dev[p.Name]; dev {
		return pluginsdk.Manifest{}, fmt.Errorf("plugin %s runs from a developer socket (--plugin-dev): restart clowdrd without it first", p.Name)
	}
	h.installing.Lock()
	defer h.installing.Unlock()

	img, err := h.image(ctx, p.Image)
	if err != nil {
		return pluginsdk.Manifest{}, err
	}
	p = fillFromImage(p, img)
	if err := checkGrants(p.Grants); err != nil {
		return pluginsdk.Manifest{}, err
	}
	if p.Memory <= 0 {
		return pluginsdk.Manifest{}, errors.New("a plugin needs a memory limit (--memory)")
	}
	p.ImageID = img.ID
	old, oldErr := h.Store.Plugin(p.Name)
	now := time.Now()
	p.Installed, p.Updated = now, now
	if oldErr == nil {
		p.Installed = old.Installed
	}
	// From here the old container is replaced: a caller that goes away (a client that hangs up)
	// must not leave the plugin half installed, so the rest does not stop with ctx.
	ctx = context.WithoutCancel(ctx)
	if err := h.remove(ctx, p.Name); err != nil {
		return pluginsdk.Manifest{}, err
	}
	back := func(err error) (pluginsdk.Manifest, error) {
		if rerr := h.remove(ctx, p.Name); rerr != nil {
			h.log().Error("plugin: the new version's container is still there", "plugin", p.Name, "err", rerr)
		}
		if oldErr == nil {
			if _, rerr := h.start(ctx, old); rerr != nil {
				h.log().Error("plugin: the previous version did not start again either", "plugin", p.Name, "err", rerr)
			}
		}
		// an official image that failed is built again from the release when it is tried
		// again; kept, it would only take disk
		if _, ok := official(p.Image); ok && (oldErr != nil || old.ImageID != p.ImageID) {
			h.removeImage(ctx, p)
		}
		return pluginsdk.Manifest{}, err
	}
	m, err := h.start(ctx, p)
	if err != nil {
		return back(err)
	}
	p.Version, p.Mounts = m.Version, nil
	if has(m, pluginsdk.CapMounts) {
		p.Mounts = m.Mounts
	}
	if err := h.Store.PutPlugin(p); err != nil {
		return back(fmt.Errorf("save the plugin: %w", err))
	}
	if oldErr == nil && old.ImageID != p.ImageID {
		h.removeImage(ctx, old)
	}
	h.Sync(ctx, p.Name)
	return m, nil
}

// image finds ref locally or pulls it.
func (h *Host) image(ctx context.Context, ref string) (runtime.ImageInspect, error) {
	if ref == "" {
		return runtime.ImageInspect{}, errors.New("no image")
	}
	if img, err := h.Docker.ImageInspect(ctx, ref); err == nil {
		return img, nil
	}
	if name, ok := official(ref); ok {
		if err := h.buildOfficial(ctx, ref, name); err != nil {
			return runtime.ImageInspect{}, err
		}
		return h.Docker.ImageInspect(ctx, ref)
	}
	if err := h.Docker.ImagePull(ctx, ref); err != nil {
		return runtime.ImageInspect{}, fmt.Errorf("pull %s: %w", ref, err)
	}
	return h.Docker.ImageInspect(ctx, ref)
}

// start creates and starts the container of p and waits for its manifest.
func (h *Host) start(ctx context.Context, p store.Plugin) (pluginsdk.Manifest, error) {
	dir, sockDir, err := h.pluginDirs(p.Name)
	if err != nil {
		return pluginsdk.Manifest{}, err
	}
	os.Remove(filepath.Join(sockDir, socketName))
	os.Remove(filepath.Join(dir, socketName)) // where an older clowdrd had it
	labels := pluginLabels(p.Name)
	if err := h.Docker.VolumeEnsure(ctx, VolumeName(p.Name), labels); err != nil {
		return pluginsdk.Manifest{}, err
	}
	if err := h.listenHost(p.Name, filepath.Join(dir, hostSocketName)); err != nil {
		return pluginsdk.Manifest{}, fmt.Errorf("host API of the plugin: %w", err)
	}
	env := []string{
		pluginsdk.EnvPlugin + "=" + p.Name,
		pluginsdk.EnvSocket + "=" + sockInside + "/" + socketName,
		pluginsdk.EnvHost + "=" + socketInside + "/" + hostSocketName,
		pluginsdk.EnvData + "=" + dataInside,
	}
	if h.Domain != nil {
		env = append(env, pluginsdk.EnvDomain+"="+h.Domain())
	}
	// a Go plugin collects garbage before it reaches its limit instead of being killed at it,
	// unless the admin set its own
	if _, own := p.Env["GOMEMLIMIT"]; !own {
		env = append(env, fmt.Sprintf("GOMEMLIMIT=%dB", p.Memory*85/100))
	}
	keys := make([]string, 0, len(p.Env))
	for k := range p.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		env = append(env, k+"="+p.Env[k])
	}
	cfgLabels := map[string]string{runtime.LabelMemory: fmt.Sprint(p.Counted()), labelLayout: layout}
	for k, v := range labels {
		cfgLabels[k] = v
	}
	network := "none"
	if slices.Contains(p.Grants, pluginsdk.CapEgress) {
		network = "bridge"
	}
	var lim Limits
	if h.Limits != nil {
		lim = h.Limits()
	}
	id, err := h.Docker.ContainerCreate(ctx, runtime.ContainerConfig{
		Name:              containerName(p.Name),
		Image:             p.ImageID,
		Env:               env,
		Labels:            cfgLabels,
		Memory:            p.Memory,
		MemoryReservation: p.Reserve,
		Restart:           "unless-stopped",
		Network:           network,
		Mounts: []runtime.Mount{
			{Type: "bind", Source: dir, Target: socketInside, ReadOnly: true},
			{Type: "bind", Source: sockDir, Target: sockInside},
			{Type: "volume", Source: VolumeName(p.Name), Target: dataInside},
		},
		ReadOnly: true,
		// the root is read-only: /tmp is for a library that needs one, in the plugin's memory
		Tmpfs:    map[string]string{"/tmp": "size=16m"},
		Pids:     lim.Pids,
		NanoCPUs: int64(lim.CPUs * 1e9),
		Hardened: true,
		// the plugin's output (clowctl plugin logs) is rotated, never unbounded on the disk
		Log: &runtime.LogConfig{Type: "json-file", Config: map[string]string{"max-size": "5m", "max-file": "2"}},
		// it serves on a socket and writes to its own volume: no capability needed
		DropAllCaps: true,
	})
	if err != nil {
		return pluginsdk.Manifest{}, fmt.Errorf("create plugin container: %w", err)
	}
	if err := h.Docker.ContainerStart(ctx, id); err != nil {
		return pluginsdk.Manifest{}, fmt.Errorf("start plugin container: %w", err)
	}
	return h.connect(ctx, p.Name, p.Grants)
}

// connect waits for the plugin's manifest on its socket and checks it.
func (h *Host) connect(ctx context.Context, name string, grants []string) (pluginsdk.Manifest, error) {
	sock := h.socket(name)
	in := &instance{socket: sock, client: unixClient(sock), used: time.Now()}
	m, err := h.waitManifest(ctx, in, "did not answer on its socket", name)
	if err != nil {
		return pluginsdk.Manifest{}, err
	}
	if err := checkManifest(m, name, grants); err != nil {
		return pluginsdk.Manifest{}, err
	}
	if err := h.checkMountsFree(name, m.Mounts); err != nil {
		return pluginsdk.Manifest{}, err
	}
	in.manifest = m
	h.mu.Lock()
	if h.running == nil {
		h.running = map[string]*instance{}
	}
	h.running[name] = in
	var waiting []pluginsdk.Notification
	if has(m, pluginsdk.CapNotifyDeliver) {
		waiting, h.waiting = h.waiting, nil
	}
	h.mu.Unlock()
	for _, n := range waiting {
		h.Notify(n)
	}
	if has(m, pluginsdk.CapProjects) {
		h.drain(name)
	}
	return m, nil
}

// waitManifest asks a starting plugin for its manifest until it answers or h.wait() is up;
// failed says what went wrong then.
func (h *Host) waitManifest(ctx context.Context, in *instance, failed, name string) (pluginsdk.Manifest, error) {
	deadline := time.Now().Add(h.wait())
	for {
		m, err := in.fetchManifest(ctx)
		if err == nil {
			return m, nil
		}
		if time.Now().After(deadline) {
			return pluginsdk.Manifest{}, fmt.Errorf("plugin %s %s within %s: %w (clowctl plugin logs %s)", name, failed, h.wait(), err, name)
		}
		select {
		case <-ctx.Done():
			return pluginsdk.Manifest{}, ctx.Err()
		case <-time.After(manifestPoll):
		}
	}
}

// manifestPoll is how often a starting plugin is asked for its manifest: a Go plugin is up in
// tens of milliseconds, which a wake makes a caller wait for.
const manifestPoll = 20 * time.Millisecond

func (in *instance) fetchManifest(ctx context.Context) (pluginsdk.Manifest, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", "http://plugin"+pluginsdk.PathManifest, nil)
	resp, err := in.client.Do(req)
	if err != nil {
		return pluginsdk.Manifest{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return pluginsdk.Manifest{}, fmt.Errorf("manifest: %s", resp.Status)
	}
	var m pluginsdk.Manifest
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&m); err != nil {
		return pluginsdk.Manifest{}, fmt.Errorf("manifest: %w", err)
	}
	return m, nil
}

func unixClient(sock string) *http.Client {
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialSocket(ctx, sock)
		},
		MaxIdleConns:    4,
		IdleConnTimeout: time.Minute,
	}}
}

// remove stops and removes the container of name, if there is one, and forgets the instance.
func (h *Host) remove(ctx context.Context, name string) error {
	h.mu.Lock()
	delete(h.running, name)
	h.mu.Unlock()
	h.closeHost(name)
	c := containerName(name)
	if _, err := h.Docker.ContainerInspect(ctx, c); errors.Is(err, runtime.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	h.Docker.ContainerStop(ctx, c, stopGrace)
	if err := h.Docker.ContainerRemove(ctx, c); err != nil && !errors.Is(err, runtime.ErrNotFound) {
		return err
	}
	return nil
}

func (h *Host) uninstall(ctx context.Context, name string, purge bool) error {
	h.installing.Lock()
	defer h.installing.Unlock()
	p, err := h.Store.Plugin(name)
	if err != nil {
		return err
	}
	if err := h.remove(ctx, name); err != nil {
		return err
	}
	if err := h.Store.DeletePlugin(name); err != nil {
		return err
	}
	h.removeImage(ctx, p)
	os.RemoveAll(filepath.Join(h.runDir(), name))
	if purge {
		if err := h.Docker.VolumeRemove(ctx, VolumeName(name)); err != nil && !errors.Is(err, runtime.ErrNotFound) {
			return fmt.Errorf("remove the data volume: %w", err)
		}
	}
	return nil
}

func (h *Host) restart(ctx context.Context, name string) (pluginsdk.Manifest, error) {
	h.installing.Lock()
	defer h.installing.Unlock()
	p, err := h.Store.Plugin(name)
	if err != nil {
		return pluginsdk.Manifest{}, err
	}
	if err := h.remove(ctx, name); err != nil {
		return pluginsdk.Manifest{}, err
	}
	m, err := h.start(ctx, p)
	if err != nil {
		return pluginsdk.Manifest{}, err
	}
	h.Sync(ctx, name)
	return m, nil
}

// Start brings up every installed plugin and the developer ones, at clowdrd start. A plugin that
// fails is logged and left down: the rest of clowdrd does not depend on it.
//
// The plugins come up first, as they are; the official ones then move to this clowdrd's version,
// which may download and build their images.
func (h *Host) Start(ctx context.Context) {
	ps, err := h.Store.Plugins()
	if err != nil {
		h.log().Error("plugins", "err", err)
	}
	h.cleanTemp()
	defer h.followVersion(ctx, ps)
	for _, p := range ps {
		if _, dev := h.Dev[p.Name]; dev {
			continue
		}
		if err := h.ensure(ctx, p); err != nil {
			h.log().Error("plugin did not start", "plugin", p.Name, "err", err)
			h.alert(ctx, fmt.Sprintf("plugin %s did not start: %v (clowctl plugin logs %s)", p.Name, err, p.Name))
			continue
		}
		h.Sync(ctx, p.Name)
	}
	for name := range h.Dev {
		if err := h.listenHost(name, h.hostSocket(name)); err != nil {
			h.log().Error("developer plugin: no host API", "plugin", name, "err", err)
		}
		if _, err := h.connect(ctx, name, pluginsdk.Capabilities); err != nil {
			h.log().Error("developer plugin did not answer", "plugin", name, "socket", h.Dev[name], "err", err)
			continue
		}
		h.log().Info("developer plugin", "plugin", name, "socket", h.Dev[name], pluginsdk.EnvHost, h.hostSocket(name))
		h.Sync(ctx, name)
	}
}

// ensure starts the container of p unless it already runs its image, then connects.
func (h *Host) ensure(ctx context.Context, p store.Plugin) error {
	ci, err := h.Docker.ContainerInspect(ctx, containerName(p.Name))
	if err == nil && ci.Config.Image == p.ImageID && ci.Config.Labels[labelLayout] == layout {
		if _, _, err := h.pluginDirs(p.Name); err != nil {
			return err
		}
		if err := h.listenHost(p.Name, h.hostSocket(p.Name)); err != nil {
			return err
		}
		if !ci.State.Running {
			if err := h.Docker.ContainerStart(ctx, containerName(p.Name)); err != nil {
				return err
			}
		}
		_, err = h.connect(ctx, p.Name, p.Grants)
		return err
	}
	if err := h.remove(ctx, p.Name); err != nil {
		return err
	}
	_, err = h.start(ctx, p)
	return err
}

// Images are the images of the installed plugins, which GC keeps.
func (h *Host) Images() []string {
	ps, _ := h.Store.Plugins()
	var out []string
	for _, p := range ps {
		out = append(out, p.Image, p.ImageID)
	}
	return out
}

// Status is what `clowctl plugin ls` shows of one plugin.
type Status struct {
	Name         string   `json:"name"`
	Version      string   `json:"version,omitempty"`
	Image        string   `json:"image,omitempty"`
	Grants       []string `json:"grants,omitempty"`
	Capabilities []string `json:"capabilities,omitempty"`
	Memory       int64    `json:"memory,omitempty"`
	Reserve      int64    `json:"reserve,omitempty"` // what it counts against the server
	State        string   `json:"state"`             // running | sleeping | down | dev
	// Outdated is an official plugin that still runs the version of an older clowdrd.
	Outdated bool      `json:"outdated,omitempty"`
	Restarts int       `json:"restarts,omitempty"`
	Updated  time.Time `json:"updated,omitzero"`
}

// List returns the status of every plugin, installed and developer ones.
func (h *Host) List(ctx context.Context) ([]Status, error) {
	ps, err := h.Store.Plugins()
	if err != nil {
		return nil, err
	}
	out := []Status{}
	for _, p := range ps {
		if _, dev := h.Dev[p.Name]; dev {
			continue
		}
		st := Status{Name: p.Name, Version: p.Version, Image: p.Image, Grants: p.Grants, Memory: p.Memory, Reserve: p.Counted(), Updated: p.Updated, State: "down", Outdated: h.outdated(p)}
		if ci, err := h.Docker.ContainerInspect(ctx, containerName(p.Name)); err == nil {
			st.Restarts = ci.RestartCount
			if ci.State.Running && !ci.State.Restarting && h.instance(p.Name) != nil {
				st.State = "running"
			} else if h.asleep(p.Name) {
				st.State = "sleeping"
			}
		}
		if in := h.instance(p.Name); in != nil {
			st.Capabilities = in.manifest.Capabilities
		}
		out = append(out, st)
	}
	for name, sock := range h.Dev {
		st := Status{Name: name, Image: sock, State: "down"}
		if in := h.instance(name); in != nil {
			st.State, st.Version, st.Capabilities = "dev", in.manifest.Version, in.manifest.Capabilities
		}
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Logs returns the output of the plugin's container.
func (h *Host) Logs(ctx context.Context, name string, follow bool, tail string) (io.ReadCloser, error) {
	if _, err := h.Store.Plugin(name); err != nil {
		return nil, err
	}
	return h.Docker.ContainerLogs(ctx, containerName(name), follow, tail, time.Time{})
}

// Installed lists the installed plugins, running, sleeping or down (one that is down answers
// 503, which says more than a plugin that is not there), and the developer plugins.
func (h *Host) Installed() []string {
	ps, _ := h.Store.Plugins()
	out := slices.Collect(maps.Keys(h.Dev))
	for _, p := range ps {
		if !slices.Contains(out, p.Name) {
			out = append(out, p.Name)
		}
	}
	slices.Sort(out)
	return out
}

// runningWhere is a snapshot of the running plugins (sleeping ones among them) that keep says
// yes to; nil keep takes them all.
func (h *Host) runningWhere(keep func(name string, in *instance) bool) map[string]*instance {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make(map[string]*instance, len(h.running))
	for name, in := range h.running {
		if keep == nil || keep(name, in) {
			out[name] = in
		}
	}
	return out
}

// delivers is what runningWhere keeps for the plugins that deliver notifications.
func delivers(_ string, in *instance) bool { return has(in.manifest, pluginsdk.CapNotifyDeliver) }

func (h *Host) alert(ctx context.Context, text string) {
	if h.Alert != nil {
		h.Alert(ctx, text)
	}
}

func (h *Host) instance(name string) *instance {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.running[name]
}

func (h *Host) log() *slog.Logger {
	if h.Log != nil {
		return h.Log
	}
	return slog.Default()
}

// ErrOwnData is a plugin volume that holds data the plugin wrote itself, which Seed does not
// overwrite.
var ErrOwnData = errors.New("the plugin has data of its own")

// seededFile marks a volume Seed filled: filled once, it is the plugin's from then on.
// seedingFile marks one it began to fill: what is there is its own, from a try that failed.
const (
	seededFile  = ".clowdr-seeded"
	seedingFile = ".clowdr-seeding"
)

// Seed fills the data volume of plugin name from outside it (a migration of data clowdrd kept
// before the plugin existed): fn gets the volume's folder on the host, and what it leaves there
// is given to uid:gid, the user the plugin's image runs as. A running plugin is stopped first;
// the caller installs or restarts it after. It fills a volume once: one it filled before is left
// as the plugin has it since (seeded false), and one with data the plugin wrote without it is
// ErrOwnData.
func (h *Host) Seed(ctx context.Context, name string, uid, gid int, fn func(dir string) error) (seeded bool, err error) {
	h.installing.Lock() // no install or restart of the plugin while its volume is filled
	defer h.installing.Unlock()
	labels := pluginLabels(name)
	if err := h.Docker.VolumeEnsure(ctx, VolumeName(name), labels); err != nil {
		return false, err
	}
	v, err := h.Docker.VolumeInspect(ctx, VolumeName(name))
	if err != nil {
		return false, err
	}
	if v.Mountpoint == "" {
		return false, fmt.Errorf("volume %s has no folder on this host", VolumeName(name))
	}
	if _, err := os.Lstat(filepath.Join(v.Mountpoint, seededFile)); err == nil {
		return false, nil // filled once: the plugin keeps running on it
	}
	// the plugin is stopped before its volume is looked at: it must not change what is checked
	h.mu.Lock()
	delete(h.running, name)
	h.mu.Unlock()
	if _, err := h.Docker.ContainerInspect(ctx, containerName(name)); err == nil {
		if err := h.Docker.ContainerStop(ctx, containerName(name), stopGrace); err != nil {
			return false, fmt.Errorf("stop plugin %s to fill its volume: %w", name, err)
		}
	}
	es, err := os.ReadDir(v.Mountpoint)
	if err != nil {
		return false, err
	}
	names := make([]string, 0, len(es))
	for _, e := range es {
		names = append(names, e.Name())
	}
	switch {
	case slices.Contains(names, seededFile):
		return false, nil
	case slices.Contains(names, seedingFile):
		for _, n := range names { // a try that failed halfway: its own files, links among them
			if err := os.RemoveAll(filepath.Join(v.Mountpoint, n)); err != nil {
				return false, err
			}
		}
	case len(names) > 0:
		return false, fmt.Errorf("%w in volume %s", ErrOwnData, VolumeName(name))
	}
	seeding := filepath.Join(v.Mountpoint, seedingFile)
	if err := os.WriteFile(seeding, nil, 0o644); err != nil {
		return false, err
	}
	if err := fn(v.Mountpoint); err != nil {
		// what it wrote goes at once, not at the next try: a copy that filled the disk must
		// not keep it full until then. The marker stays, so the next try starts over.
		if es, rerr := os.ReadDir(v.Mountpoint); rerr == nil {
			for _, e := range es {
				if e.Name() != seedingFile {
					os.RemoveAll(filepath.Join(v.Mountpoint, e.Name()))
				}
			}
		}
		return false, err
	}
	if err := giveAway(v.Mountpoint, uid, gid); err != nil {
		return false, err
	}
	if err := os.WriteFile(filepath.Join(v.Mountpoint, seededFile), []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o644); err != nil {
		return false, err
	}
	return true, os.Remove(seeding)
}

// giveAway gives what is in dir to uid:gid. A file with other hard links (one clowdrd's own
// data shares) stays root's, only readable, so the plugin cannot change the original through it:
// the plugins replace a file, never write into it.
func giveAway(dir string, uid, gid int) error {
	if os.Geteuid() != 0 {
		return nil // only root gives files away; clowdrd runs as root, its tests do not
	}
	return filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() && linked(path) {
			return os.Chmod(path, 0o644)
		}
		return os.Lchown(path, uid, gid)
	})
}

// linked tells whether the regular file at path has other hard links.
func linked(path string) bool {
	fi, err := os.Lstat(path)
	if err != nil {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && uint64(st.Nlink) > 1
}
