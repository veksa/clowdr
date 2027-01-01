// Package daemon wires clowdrd together: state, docker, registry, nginx and the API.
package daemon

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/veksa/clowdr/internal/acme"
	"github.com/veksa/clowdr/internal/api"
	"github.com/veksa/clowdr/internal/auth"
	"github.com/veksa/clowdr/internal/config"
	"github.com/veksa/clowdr/internal/deploy"
	"github.com/veksa/clowdr/internal/ingress"
	"github.com/veksa/clowdr/internal/logs"
	"github.com/veksa/clowdr/internal/monitor"
	"github.com/veksa/clowdr/internal/plugin"
	"github.com/veksa/clowdr/internal/registry"
	"github.com/veksa/clowdr/internal/runtime"
	"github.com/veksa/clowdr/internal/store"
	"github.com/veksa/clowdr/pluginsdk"
)

type Options struct {
	PlatformPath string
	StateDir     string // /var/lib/clowdr
	// RegistryDir switches the registry to a plain directory (development without the
	// containerd image store: pushed images are not visible to docker).
	RegistryDir    string
	Containerd     string // containerd socket
	TLSListen      string // used without a domain, e.g. ":7443"
	Version        string
	MinDockerMajor int
	// PluginDev runs these plugins from a developer's socket instead of their containers.
	PluginDev map[string]string
}

func Run(ctx context.Context, o Options, log *slog.Logger) error {
	started := time.Now() // before any line is collected (moveToPlugins)
	if o.MinDockerMajor == 0 {
		o.MinDockerMajor = 29
	}
	plat, err := loadPlatform(o.PlatformPath, log)
	if err != nil {
		return err
	}
	if !config.VersionedImage(plat.Nginx.Image) {
		log.Warn("nginx.image in platform.yml has no version: clowdrd pulls it only when it is missing, so it never gets security fixes; pin a version and bump it by hand",
			"image", plat.Nginx.Image, "example", config.DefaultNginxImage)
	}
	for _, dir := range []string{ingress.ProjectsDir, ingress.CertDir, ingress.RunDir, api.ACMEDir, o.StateDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}

	st, err := store.Open(filepath.Join(o.StateDir, "state.db"))
	if err != nil {
		return err
	}
	defer st.Close()
	if err := seedProjects(st, plat); err != nil {
		return err
	}
	if err := markMoveStart(st, o.StateDir, started); err != nil {
		return err
	}

	docker, info, err := connectDocker(ctx, o, log)
	if err != nil {
		return err
	}
	tuneConntrack(log)
	if o.RegistryDir == "" { // not on a development machine
		go keepMetadataBlocked(ctx, log)
	}

	regStore, regKind, closeRegistry, err := openRegistry(o, info.Driver, log)
	if err != nil {
		return err
	}
	defer closeRegistry()

	current := plat
	ing := &ingress.Controller{Dir: ingress.ConfDir, Nginx: deploy.NginxExec{Docker: docker}}
	prober := deploy.HTTPProber()

	// Logs: containers -> fluentd protocol, nginx -> syslog socket; buffered in tmpfs, flushed
	// to disk in compressed batches.
	mon := &monitor.Monitor{Docker: docker, Store: st, Prober: prober, Platform: func() *config.Platform { return current }, StateDir: o.StateDir, Log: log}
	mon.Init()
	// Server plugins (docs/plugin-host.md): containers of their own, started below once nginx
	// runs; nothing else waits for them. Those that follow a kind of lines (the analytics
	// plugin) get them as they are stored.
	plugins := &plugin.Host{Docker: docker, Store: st, Log: log, Dev: o.PluginDev, Version: o.Version, TempDir: filepath.Join(o.StateDir, "tmp"),
		Limits: func() plugin.Limits { return plugin.Limits{Pids: current.Limits.Pids, CPUs: current.Limits.CPUs} },
		Domain: func() string { return current.Domain }}
	onLine := func(k logs.Key, l logs.Line) {
		mon.OnLine(k, l)
		plugins.Line(k, l)
	}
	logStore, stopLogs, err := startLogs(ctx, o, st, func() *config.Platform { return current }, onLine, log)
	if err != nil {
		return err
	}
	defer stopLogs()
	plugins.Streams = logStore
	// Alerts go out as notifications, to the plugins that deliver them.
	events := &monitor.Events{Logs: logStore, Alert: func(ev monitor.Event, detail string) {
		plugins.Notify(pluginsdk.Notification{Time: ev.Time, Project: ev.Project, Service: ev.Service, Source: pluginsdk.SourceServer,
			Kind: ev.Kind, Severity: string(ev.Severity), Text: ev.Message, Detail: detail})
	}}
	plugins.Alert = func(ctx context.Context, text string) {
		events.Emit(ctx, monitor.Event{Kind: "plugin", Severity: monitor.Error, Message: text}, "")
	}
	routesChanged := make(signal, 1) // wakes keepCertificates
	nginxDown := make(signal, 1)     // wakes watchNginx
	eng := deploy.New(docker, st, func() *config.Platform { return current }, ing, log, deploy.Hooks{
		Prober:  prober,
		Syslog:  true,
		LogTail: logStore.Tail,
		MoveLogs: func(old, name string) {
			logStore.RenameProject(old, name)
			plugins.ProjectRenamed(old, name)
		},
		DropLogs: func(project, service string) {
			if service != "" {
				logStore.RemoveService(project, service)
				return
			}
			logStore.RemoveProject(project)
			plugins.ProjectRemoved(project)
		},
		KeepImages: plugins.Images,
		NginxDown:  nginxDown.send,
		LogConfig:  fluentdLogConfig,
		// Migrate output is masked by the engine and stored as replica 0 of its release.
		MigrateLog: func(project, service string, release uint64, stderr bool, line string) {
			logStore.Append(logs.Key{Project: project, Kind: logs.KindApp, Name: service}, logs.Line{T: time.Now().UnixNano(), R: release, E: stderr, L: line})
		},
		OnEvent: func(ctx context.Context, project, service, kind string, failed bool, msg string) {
			sev := monitor.Info
			if failed {
				sev = monitor.Error
			}
			events.Emit(ctx, monitor.Event{Project: project, Service: service, Kind: kind, Severity: sev, Message: msg}, "")
		},
		RoutesChanged: routesChanged.send,
	})
	mon.Logs, mon.Events = logStore, events
	mon.NginxDown = nginxDown.send
	warnings := &startWarnings{}
	go mon.Run(ctx)
	go startPlugins(ctx, plugins, func() bool { return settle(ctx, st, o.StateDir, started, plugins, plat, log, warnings) })

	if err := bringUp(ctx, eng, log); err != nil {
		return err
	}

	if err := bootstrapAdmin(st, o.StateDir, log); err != nil {
		return err
	}

	srv := &api.Server{Warnings: warnings.all, Store: st, Engine: eng, Log: log, Version: o.Version, RegistryKind: regKind, Logs: logStore, Events: events, StateDir: o.StateDir, Plugins: plugins,
		MovePending: func(name string) bool { return movePending(st, o.StateDir, started, name) }}
	reg := &registry.Handler{Store: regStore, Owners: st, Authorize: srv.RegistryAuthorize, Log: log,
		OnTag: func(_ context.Context, repo, tag string, _ registry.Descriptor) {
			eng.Pushed(registry.ImagePrefix + repo + ":" + tag)
		},
		MaxBlob: func() int64 { return int64(current.Limits.MaxBlob) },
		LowDisk: func() error { return lowDisk(o.StateDir) }}
	srv.Registry = reg
	handler := srv.Handler()

	ls := &listeners{handler: handler, log: log, failed: make(chan error, 3)}
	if err := ls.open(o, plat); err != nil {
		return err
	}

	certs := &acme.Manager{
		Directory: plat.ACMEDirectory, Email: plat.ACMEEmail, StateDir: o.StateDir,
		CertDir: ingress.CertDir, ChallengeDir: api.ACMEDir, Log: log,
	}
	go keepCertificates(ctx, certs, eng, routesChanged, log)
	go watchNginx(ctx, eng, nginxDown, log)
	// Services with sleep_after go to sleep here.
	go every(ctx, 30*time.Second, func() { eng.SleepIdle(ctx) })
	// Housekeeping.
	go every(ctx, 10*time.Minute, func() {
		reg.ExpireUploads(ctx, time.Hour)
		if _, err := eng.GC(ctx); err != nil {
			log.Warn("gc", "err", err)
		}
		if err := eng.RecoverNginx(ctx); err != nil {
			log.Error("nginx", "err", err)
		}
	})

	select {
	case <-ctx.Done():
	case err = <-ls.failed:
	}
	log.Info("shutting down")
	ls.shutdown()
	eng.WaitDrains()
	return err
}

// bringUp puts the server in order before anything deploys: nginx runs, and nothing is left
// half-done.
func bringUp(ctx context.Context, eng *deploy.Engine, log *slog.Logger) error {
	// nginx: make sure the container runs on the current config (checked reload if it already ran).
	if err := eng.StartNginx(ctx); err != nil {
		return err
	}
	// Finish what a killed clowdrd or a reboot left half-done, before anything deploys.
	if err := eng.Recover(ctx); err != nil {
		log.Error("recover", "err", err)
	}
	if res, err := eng.GC(ctx); err != nil {
		log.Warn("gc", "err", err)
	} else if len(res.Containers)+len(res.Images) > 0 {
		log.Info("gc", "containers", res.Containers, "images", res.Images)
	}
	return nil
}

// connectDocker finds a docker clowdr can work with.
func connectDocker(ctx context.Context, o Options, log *slog.Logger) (*runtime.Docker, runtime.Info, error) {
	docker, err := runtime.New()
	if err != nil {
		return nil, runtime.Info{}, err
	}
	info, err := docker.Info(ctx)
	if err != nil {
		return nil, info, fmt.Errorf("docker is not reachable: %w", err)
	}
	return docker, info, checkDocker(info, o, log)
}

// openRegistry is where pushed images are kept, and the name of that kind of store.
func openRegistry(o Options, driver string, log *slog.Logger) (images registry.Store, kind string, closeStore func() error, err error) {
	if o.RegistryDir != "" {
		log.Warn("registry uses a plain directory: pushed images are NOT visible to docker", "dir", o.RegistryDir)
		return &registry.FSStore{Dir: o.RegistryDir}, "fs", func() error { return nil }, nil
	}
	cs, err := registry.NewContainerdStore(o.Containerd, driver)
	if err != nil {
		return nil, "", nil, err
	}
	return cs, "containerd", cs.Close, nil
}

// signal wakes a loop that may be busy: however many come meanwhile, it wakes once.
type signal chan struct{}

func (s signal) send() {
	select {
	case s <- struct{}{}:
	default:
	}
}

// every runs f once a period, until ctx ends.
func every(ctx context.Context, period time.Duration, f func()) {
	t := time.NewTicker(period)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			f()
		}
	}
}

// startPlugins starts the plugins and settles what platform.yml says of them. A move or a declared
// plugin that failed (no network, a release not published yet) is tried again soon, then hourly
// (settleAfter), not only at the next start.
func startPlugins(ctx context.Context, plugins *plugin.Host, settle func() (retry bool)) {
	plugins.Start(ctx)
	retry := settle()
	go plugins.Run(ctx)
	for try := 0; retry; try++ {
		select {
		case <-ctx.Done():
			return
		case <-time.After(settleAfter(try)):
		}
		retry = settle()
	}
}

// keepCertificates keeps those of deploy.<domain> and of `tls: direct` domains: checked on start,
// after route changes and twice a day; nginx reloads when a certificate was issued.
func keepCertificates(ctx context.Context, certs *acme.Manager, eng *deploy.Engine, routesChanged signal, log *slog.Logger) {
	t := time.NewTicker(12 * time.Hour)
	defer t.Stop()
	for {
		issued, err := certs.Ensure(ctx, eng.CertDomains())
		if err != nil {
			log.Error("acme", "err", err)
		}
		if len(issued) > 0 {
			if err := eng.RenderAll(ctx); err != nil {
				log.Error("nginx after new certificates", "err", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-routesChanged:
		}
	}
}

// watchNginx brings nginx back: docker restarts a crashed nginx itself, but not one that was stopped
// or removed, and not one that could not start with clowdrd (a port still taken). It is checked
// shortly after it went down, until it runs.
func watchNginx(ctx context.Context, eng *deploy.Engine, down signal, log *slog.Logger) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-down:
		}
		for i := 0; i < 12; i++ {
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
			}
			err := eng.RecoverNginx(ctx)
			if err == nil {
				break
			}
			log.Error("nginx", "err", err)
		}
	}
}

// listeners serve the API and the registry on every address clowdrd listens on.
type listeners struct {
	handler http.Handler
	log     *slog.Logger
	servers []*http.Server
	failed  chan error // a server that stopped by itself; room for one of each address
}

// open listens on the socket nginx proxies to, and on the addresses of platform.yml and of the flags.
func (ls *listeners) open(o Options, plat *config.Platform) error {
	// Unix socket: nginx proxies deploy.<domain> and ACME challenges here.
	os.Remove(ingress.APISocket)
	ul, err := net.Listen("unix", ingress.APISocket)
	if err != nil {
		return err
	}
	os.Chmod(ingress.APISocket, 0o666) // nginx workers run unprivileged; every request still needs a token
	ls.serve(ul, "unix:"+ingress.APISocket)

	if plat.Listen != "" {
		tl, err := net.Listen("tcp", plat.Listen)
		if err != nil {
			return err
		}
		ls.serve(tl, "http://"+plat.Listen)
	}

	if plat.Domain == "" && o.TLSListen != "" {
		cert, fp, err := selfSignedCert(filepath.Join(o.StateDir, "tls"))
		if err != nil {
			return err
		}
		tl, err := tls.Listen("tcp", o.TLSListen, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
		if err != nil {
			return err
		}
		ls.serve(tl, "https://"+o.TLSListen)
		ls.log.Info("no domain configured: API and registry use a self-signed certificate", "fingerprint", fp)
		os.WriteFile(filepath.Join(o.StateDir, "tls", "fingerprint"), []byte(fp+"\n"), 0o644)
	}
	return nil
}

func (ls *listeners) serve(l net.Listener, what string) {
	hs := &http.Server{Handler: ls.handler, ReadHeaderTimeout: 30 * time.Second}
	ls.servers = append(ls.servers, hs)
	ls.log.Info("listening", "on", what)
	go func() {
		if err := hs.Serve(l); err != nil && !errors.Is(err, http.ErrServerClosed) {
			ls.failed <- fmt.Errorf("%s: %w", what, err)
		}
	}()
}

// shutdown lets the requests in flight end, for half a minute at most.
func (ls *listeners) shutdown() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, hs := range ls.servers {
		hs.Shutdown(ctx)
	}
}

func loadPlatform(path string, log *slog.Logger) (*config.Platform, error) {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(path, []byte(config.DefaultPlatform), 0o600); err != nil {
			return nil, err
		}
		log.Info("wrote default platform config", "path", path)
	}
	// It may hold the Telegram bot token; install.sh and older versions created it 0644.
	if fi, err := os.Stat(path); err == nil && fi.Mode().Perm()&0o077 != 0 {
		os.Chmod(path, 0o600)
	}
	return config.LoadPlatform(path)
}

func seedProjects(st *store.Store, plat *config.Platform) error {
	for name, pc := range plat.Projects {
		p, err := st.Project(name)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		p.Name, p.Domains, p.Addons, p.Memory, p.Seeded = name, pc.Domains, pc.Addons, int64(pc.Memory), true
		if err := st.PutProject(p); err != nil {
			return err
		}
	}
	return nil
}

func checkDocker(info runtime.Info, o Options, log *slog.Logger) error {
	major, _ := strconv.Atoi(strings.SplitN(info.ServerVersion, ".", 2)[0])
	log.Info("docker", "version", info.ServerVersion, "driver", info.Driver, "containerd_store", info.ContainerdStore())
	if o.RegistryDir != "" {
		return nil
	}
	if major < o.MinDockerMajor {
		return fmt.Errorf("docker %s is too old: clowdr needs Docker %d+ (curl -fsSL https://get.docker.com | sh)", info.ServerVersion, o.MinDockerMajor)
	}
	if !info.ContainerdStore() {
		return errors.New(`docker does not use the containerd image store; add {"features": {"containerd-snapshotter": true}} to /etc/docker/daemon.json and restart docker`)
	}
	return nil
}

// bootstrapAdmin creates the first admin token and stores it root-only so install.sh can
// print it once.
func bootstrapAdmin(st *store.Store, stateDir string, log *slog.Logger) error {
	ts, err := st.Tokens()
	if err != nil {
		return err
	}
	for _, t := range ts {
		if t.Admin {
			return nil
		}
	}
	secret, t := auth.New("", "", "bootstrap", true)
	if err := st.PutToken(t); err != nil {
		return err
	}
	p := filepath.Join(stateDir, "admin-token")
	if err := os.WriteFile(p, []byte(secret+"\n"), 0o600); err != nil {
		return err
	}
	log.Info("created admin token", "file", p)
	return nil
}

// lowDisk stops pushes before the disk holding the image store (containerd's, on the same
// filesystem as the state dir on a usual host) runs out: under 256MB or 2% free. A disk at 95%
// still takes deploys (the monitor alerts at disk_free_alert); a push that would empty it does not.
func lowDisk(stateDir string) error {
	dir := stateDir
	if _, err := os.Stat("/var/lib/containerd"); err == nil {
		dir = "/var/lib/containerd"
	}
	free, total, ok := monitor.DiskFree(dir)
	if !ok || total == 0 {
		return nil
	}
	if free < 256<<20 || free*100/total < 2 {
		return fmt.Errorf("server disk is almost full (%s free): pushes are paused", config.FormatBytes(free))
	}
	return nil
}

// startWarnings are what went wrong at start, for platform status.
type startWarnings struct {
	mu   sync.Mutex
	keys []string
	by   map[string][]string
}

// set replaces the warnings of key: what one more try of the same thing says now.
func (w *startWarnings) set(key string, ws []string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.put(key, ws)
}

func (w *startWarnings) put(key string, ws []string) {
	if w.by == nil {
		w.by = map[string][]string{}
	}
	if _, ok := w.by[key]; !ok {
		w.keys = append(w.keys, key)
	}
	w.by[key] = ws
}

func (w *startWarnings) all() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []string
	for _, k := range w.keys {
		out = append(out, w.by[k]...)
	}
	return out
}

// settle moves the data of an older clowdrd into its plugins and installs the plugins
// platform.yml declares, and reports whether something failed and is to be tried again. A move
// that failed holds back only its own plugin: the others, the one delivering alerts among them,
// are installed all the same.
func settle(ctx context.Context, st *store.Store, stateDir string, started time.Time, plugins *plugin.Host, plat *config.Platform, log *slog.Logger, warnings *startWarnings) (retry bool) {
	ws, failed := moveToPlugins(ctx, st, stateDir, started, plugins, plat, log)
	warnings.set("moves", ws)
	warnings.set("changed", changedSinceMove(st))
	return installDeclared(ctx, plugins, plat, log, failed) > 0 || len(ws) > 0
}

// settleAfter is how long after failed try n (from 0) a move or a declared plugin is tried
// again: soon at first, as the cause is often brief (a network or GitHub outage), then hourly.
func settleAfter(n int) time.Duration {
	steps := []time.Duration{time.Minute, 2 * time.Minute, 5 * time.Minute, 10 * time.Minute, 30 * time.Minute}
	if n < len(steps) {
		return steps[n]
	}
	return time.Hour
}

// declared is the install of plugin name as platform.yml declares it: its config goes in the
// environment, as JSON.
func declared(name string, c config.InstallConf) (store.Plugin, error) {
	p := store.Plugin{Name: name, Image: c.Image, Grants: c.Grants, Memory: int64(c.Memory), Reserve: int64(c.Reserve), Env: maps.Clone(c.Env)}
	if c.Config != nil {
		b, err := json.Marshal(c.Config)
		if err != nil {
			return p, fmt.Errorf("config: %w", err)
		}
		if p.Env == nil {
			p.Env = map[string]string{}
		}
		p.Env[pluginsdk.EnvConfig] = string(b)
	}
	return p, nil
}

// installDeclared installs the plugins platform.yml declares (install:, notify.telegram, npm,
// analytics) that are not installed as declared, but the held ones, whose data is still to move
// (moveToPlugin installs them with it), and returns how many failed. One that fails is logged
// and alerted (Ensure); platform status lists it as missing.
func installDeclared(ctx context.Context, plugins *plugin.Host, plat *config.Platform, log *slog.Logger, held []string) (failed int) {
	installed, err := plugins.Store.Plugins()
	if err != nil {
		log.Error("plugins declared in platform.yml", "err", err)
		return 1
	}
	ps, errs := wantedPlugins(plat, installed)
	for name, err := range errs {
		log.Error("plugin declared in platform.yml", "plugin", name, "err", err) // the same next time: platform.yml must change
	}
	for _, p := range ps {
		if slices.Contains(held, p.Name) {
			continue // its data did not move yet: installed with it (moveToPlugin)
		}
		if err := plugins.Ensure(ctx, p); err != nil {
			log.Error("plugin declared in platform.yml did not install", "plugin", p.Name, "err", err)
			failed++
		}
	}
	return failed
}

// wantedPlugins are the plugins platform.yml declares, as they should be installed, by name,
// and the declarations that cannot be. An official plugin platform.yml configures (npm,
// analytics) that is installed without an install: entry gets platform.yml's config too, so a
// change there reaches it; it keeps its other environment and its memory.
func wantedPlugins(plat *config.Platform, installed []store.Plugin) (ps []store.Plugin, errs map[string]error) {
	decl := plat.DeclaredPlugins()
	for _, p := range installed {
		c, ok := plat.OfficialConfig(p.Name)
		if _, entry := plat.Install[p.Name]; ok && p.Official && !entry {
			c.Env = maps.Clone(p.Env)
			delete(c.Env, pluginsdk.EnvConfig)
			if c.Memory == 0 {
				c.Memory = config.Bytes(p.Memory)
			}
			decl[p.Name] = c
		}
	}
	errs = map[string]error{}
	for _, name := range slices.Sorted(maps.Keys(decl)) {
		p, err := declared(name, decl[name])
		if err != nil {
			errs[name] = err
			continue
		}
		ps = append(ps, p)
	}
	return ps, errs
}
