package pluginsdk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

// Plugin is a server plugin written in Go: its manifest and its handlers. A nil handler leaves
// that kind of route out.
//
//	p := &pluginsdk.Plugin{Name: "hello", Version: "1.0.0", Public: mux}
//	p.Run(nil)
type Plugin struct {
	Name        string
	Version     string
	Description string
	// Public serves https://deploy.<domain>/x/<name>/… and the plugin routes of projects'
	// domains; Project serves /v1/projects/<project>/x/<name>/…; Admin /v1/x/<name>/…. Each sees
	// only its own path: "/x/hello/a?b=1" arrives as "/a?b=1".
	Public  http.Handler
	Project http.Handler
	Admin   http.Handler
	// Events takes the project events (and asks for them); an error makes clowdrd try again.
	Events func(ctx context.Context, e Event) error
	// Deliver takes the notifications to deliver (and asks for them): the server's alerts and
	// what plugins send. An error has clowdrd try again.
	Deliver func(ctx context.Context, n Notification) error
	// Sends asks to send notifications with Host.Notify.
	Sends bool
	// Prepare checks a service's plugins.<name> block before its deploy (an error refuses the
	// deploy with its message) and may claim paths of the service's domains.
	Prepare func(ctx context.Context, s Service) (Prepared, error)
	// Live runs once a release of such a service is live, after a deploy or a rollback; what it
	// writes to out shows in clowctl's output, line by line. An error is shown, the release
	// stays live.
	Live func(ctx context.Context, r Release, out io.Writer) error
	// CLI runs clowctl <name> <args…> and returns its exit code.
	CLI func(ctx context.Context, c CLICall, stdout, stderr io.Writer) int
	// Status is what is wrong with the plugin now, shown by clowctl platform status (status.go);
	// it should answer at once, from what the plugin knows already.
	Status func(ctx context.Context) []Problem
	// ReadsSites asks to read the server's sites with Host.Fetch.
	ReadsSites bool
	// Memory is the memory limit it asks for (bytes); 0 leaves it to the admin. Reserve is what
	// it takes as a rule, which is what counts against the server; 0 counts Memory.
	Memory, Reserve int64
	// OnDemand says it does nothing between calls (no work of its own in the background):
	// clowdrd stops it when idle and starts it on the next call.
	OnDemand bool
	// Mounts are folders at the root of the deploy host that Public serves with the path as
	// is ("/npm/" gets "/npm/a").
	Mounts []string
	// ReadsLogs asks to read and follow the projects' streams with Host.ReadLog and
	// Host.FollowLog; WritesLogs to append to their analytics streams with Host.AppendLog.
	ReadsLogs, WritesLogs bool
	// Egress asks for a network with a way out.
	Egress bool
}

// Manifest is what the plugin tells clowdrd: the capabilities follow from its handlers.
func (p *Plugin) Manifest() Manifest {
	m := Manifest{Name: p.Name, Version: p.Version, API: API, Description: p.Description, Memory: p.Memory, Reserve: p.Reserve, OnDemand: p.OnDemand, Status: p.Status != nil, Mounts: p.Mounts}
	for _, c := range []struct {
		on  bool
		cap string
	}{{p.Public != nil, CapPublic}, {len(p.Mounts) > 0, CapMounts}, {p.Project != nil, CapProject}, {p.Admin != nil, CapAdmin}, {p.Events != nil, CapProjects}, {p.Deliver != nil, CapNotifyDeliver}, {p.Sends, CapNotifySend}, {p.Prepare != nil || p.Live != nil, CapDeploy}, {p.CLI != nil, CapCLI}, {p.ReadsSites, CapSites}, {p.ReadsLogs, CapLogsRead}, {p.WritesLogs, CapLogsWrite}, {p.Egress, CapEgress}} {
		if c.on {
			m.Capabilities = append(m.Capabilities, c.cap)
		}
	}
	return m
}

// Handler is the whole plugin as one handler: the manifest, the events and the routes.
func (p *Plugin) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case path == PathManifest && r.Method == http.MethodGet:
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(p.Manifest())
		case path == PathEvents && r.Method == http.MethodPost:
			p.serveEvent(w, r)
		case path == PathPrepare && r.Method == http.MethodPost && (p.Prepare != nil || p.Live != nil):
			p.servePrepare(w, r)
		case path == PathLive && r.Method == http.MethodPost && (p.Prepare != nil || p.Live != nil):
			p.serveLive(w, r)
		case path == PathCLI && r.Method == http.MethodPost && p.CLI != nil:
			p.serveCLI(w, r)
		case path == PathStatus && r.Method == http.MethodGet && p.Status != nil:
			p.serveStatus(w, r)
		case under(path, PrefixPublic) && p.Public != nil && Route(r) == RoutePublic:
			serveUnder(w, r, p.Public, PrefixPublic)
		case under(path, PrefixAdmin) && p.Admin != nil && Route(r) == RouteAdmin:
			serveUnder(w, r, p.Admin, PrefixAdmin)
		case strings.HasPrefix(path, PrefixProject) && p.Project != nil && Route(r) == RouteProject && Project(r) != "":
			serveUnder(w, r, p.Project, PrefixProject+Project(r))
		default:
			http.NotFound(w, r)
		}
	})
}

func (p *Plugin) serveEvent(w http.ResponseWriter, r *http.Request) {
	var e Event
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<20)).Decode(&e); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var err error
	switch {
	case e.Kind == EventNotify && e.Notify != nil && p.Deliver != nil:
		err = p.Deliver(r.Context(), *e.Notify)
	case e.Kind != EventNotify && p.Events != nil:
		err = p.Events(r.Context(), e)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func under(path, prefix string) bool {
	return path == prefix || strings.HasPrefix(path, prefix+"/")
}

// serveUnder passes r to h with prefix cut off its path.
func serveUnder(w http.ResponseWriter, r *http.Request, h http.Handler, prefix string) {
	if !under(r.URL.Path, prefix) {
		http.NotFound(w, r)
		return
	}
	r2 := r.Clone(r.Context())
	r2.URL.Path = strings.TrimPrefix(r.URL.Path, prefix)
	if r.URL.RawPath != "" {
		r2.URL.RawPath = strings.TrimPrefix(r.URL.RawPath, prefix)
	}
	if r2.URL.Path == "" {
		r2.URL.Path, r2.URL.RawPath = "/", ""
	}
	h.ServeHTTP(w, r2)
}

// ListenAndServe serves the plugin on $CLOWDR_SOCKET until ctx ends, then lets running
// requests finish for up to 10 seconds. Run with the single argument "manifest", it prints the
// manifest instead (a build puts it into the image's LabelManifest).
func (p *Plugin) ListenAndServe(ctx context.Context) error {
	if printsManifest() {
		return p.printManifest()
	}
	if err := checkArgs(); err != nil {
		return err
	}
	return p.serveEnv(ctx)
}

// serveEnv serves on the socket clowdrd gives in the environment.
func (p *Plugin) serveEnv(ctx context.Context) error {
	sock := os.Getenv(EnvSocket)
	if sock == "" {
		return errors.New(EnvSocket + " is not set: clowdrd starts a plugin with it")
	}
	return p.Serve(ctx, sock)
}

func (p *Plugin) printManifest() error { return json.NewEncoder(os.Stdout).Encode(p.Manifest()) }

// printsManifest tells whether the program was run to print its manifest (the argument
// "manifest"), which needs none of the plugin's state or settings.
func printsManifest() bool { return len(os.Args) == 2 && os.Args[1] == "manifest" }

// checkArgs refuses arguments a plugin does not take: none, or manifest.
func checkArgs() error {
	if len(os.Args) > 1 && !printsManifest() {
		return fmt.Errorf("unknown arguments %q: a plugin takes none, or manifest", os.Args[1:])
	}
	return nil
}

// Run is a plugin's main. setup (nil for none) gets the plugin ready unless the program only
// prints its manifest: it reads the config, opens the data and starts background work that ends
// with ctx. Then the plugin serves until SIGTERM or SIGINT, and Run returns once running
// requests are done, for the caller to close what setup opened. An error ends the program.
func (p *Plugin) Run(setup func(ctx context.Context) error) {
	if err := p.run(setup); err != nil {
		log.Fatalf("%s: %v", p.Name, err)
	}
}

func (p *Plugin) run(setup func(ctx context.Context) error) error {
	if printsManifest() {
		return p.printManifest()
	}
	if err := checkArgs(); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if setup != nil {
		if err := setup(ctx); err != nil {
			return err
		}
	}
	return p.serveEnv(ctx)
}

// Serve serves the plugin on the unix socket at path until ctx ends (clowdrd --plugin-dev
// <name>=<path> during development).
func (p *Plugin) Serve(ctx context.Context, path string) error {
	if p.Name == "" || p.Version == "" {
		return errors.New("a plugin needs a name and a version")
	}
	os.Remove(path)
	l, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	// clowdrd connects as root on a server; during development it may be another user.
	if err := os.Chmod(path, 0o666); err != nil {
		l.Close()
		return err
	}
	srv := &http.Server{Handler: p.Handler(), ReadHeaderTimeout: 30 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(l) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		shut, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(shut)
	}
}

// Config decodes the plugin's install.<name>.config of platform.yml into v; without one, v is
// left as it is.
func Config(v any) error {
	c := os.Getenv(EnvConfig)
	if c == "" {
		return nil
	}
	return json.Unmarshal([]byte(c), v)
}

// Principal names the clowdr token of a project or admin request.
func Principal(r *http.Request) string { return r.Header.Get(HeaderPrincipal) }

// DataDir is where the plugin keeps what must survive a restart or an upgrade.
func DataDir() string {
	if d := os.Getenv(EnvData); d != "" {
		return d
	}
	return DefaultDataDir
}

// Route is the kind of route r came by: RoutePublic, RouteProject or RouteAdmin.
func Route(r *http.Request) string { return r.Header.Get(HeaderRoute) }

// Project is the project of a project route, or of the domain a public request came to through
// a project's plugin route; empty for a public request to the deploy host.
func Project(r *http.Request) string { return r.Header.Get(HeaderProject) }

// Env is the env of the project token that made a project request.
func Env(r *http.Request) string { return r.Header.Get(HeaderEnv) }

// Admin tells whether an admin token made the request.
func Admin(r *http.Request) bool { return r.Header.Get(HeaderAdmin) == "1" }

// BaseURL is where the client reached the plugin's own paths: "https://deploy.example.com/x/ota"
// or "https://api.example.com/_ota". Absolute URLs the plugin hands out start with it.
func BaseURL(r *http.Request) string {
	return fmt.Sprintf("%s://%s%s", r.Header.Get("X-Forwarded-Proto"), r.Header.Get("X-Forwarded-Host"), r.Header.Get(HeaderPrefix))
}

// ClientIP is the address of the client.
func ClientIP(r *http.Request) string {
	ip, _, _ := strings.Cut(r.Header.Get("X-Forwarded-For"), ",")
	return strings.TrimSpace(ip)
}
