package pluginsdk

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"sync"
)

// The hooks clowdrd calls on a plugin besides its events: around a deploy (CapDeploy) and from
// clowctl (CapCLI). They are the same for every plugin; clowdrd knows none by name.

// Capabilities of the hooks and of the host API.
const (
	// CapDeploy: the deploy hooks, for services whose deploy.yml has a plugins.<name> block:
	// Prepare before a deploy, Live once a release is live.
	CapDeploy = "hooks:deploy"
	// CapCLI: clowctl <name> … runs in the plugin (Plugin.CLI) when no clowctl-<name> is on PATH.
	CapCLI = "hooks:cli"
	// CapSites: reading the sites of the server's projects through its nginx, with Host.Fetch,
	// as a visitor would, without a network of its own.
	CapSites = "sites:read"
)

// Paths of the hooks on a plugin's socket.
const (
	PathPrepare = "/_clowdr/hooks/prepare"
	PathLive    = "/_clowdr/hooks/live"
	PathCLI     = "/_clowdr/hooks/cli"
)

// Service is the service a deploy hook is about, as it is deployed.
type Service struct {
	Project string   `json:"project"`
	Name    string   `json:"name"`
	Domains []string `json:"domains,omitempty"`
	// Config is the service's plugins.<plugin> block of deploy.yml, as JSON.
	Config json.RawMessage `json:"config,omitempty"`
}

// Prepared is what Prepare answers: paths of the service's domains that go to the plugin's
// public routes, kept with the release (a rollback takes them back too).
type Prepared struct {
	Routes []HookRoute `json:"routes,omitempty"`
}

// HookRoute is a path of a service's domains the plugin serves: a folder ("/_ota/"), or with
// Exact one path ("/0a1b2c3d.txt"). The plugin sees it as "/" for a folder and as the path itself
// when Exact, with HeaderPrefix set to the folder.
type HookRoute struct {
	Path  string `json:"path"`
	Exact bool   `json:"exact,omitempty"`
}

// Release is what Live is told: a release of the service went live.
type Release struct {
	Service
	ID      uint64 `json:"id"`
	Version string `json:"version"`
	// Rollback is set when the release came back by a rollback.
	Rollback bool `json:"rollback,omitempty"`
}

// CLICall is a run of clowctl <plugin> <args…>.
type CLICall struct {
	Args    []string `json:"args"`
	Project string   `json:"project"`
	Env     string   `json:"env,omitempty"`
	Admin   bool     `json:"admin,omitempty"`
	// Services are the project's services with a plugins.<plugin> block, as deployed now.
	Services []Service `json:"services,omitempty"`
}

// CLIFrame is one line of the NDJSON answer to PathCLI: output, or the exit code at the end.
type CLIFrame struct {
	Out  string `json:"out,omitempty"`
	Err  string `json:"err,omitempty"`
	Exit *int   `json:"exit,omitempty"`
}

func (p *Plugin) servePrepare(w http.ResponseWriter, r *http.Request) {
	var s Service
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&s); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var out Prepared
	if p.Prepare != nil {
		var err error
		if out, err = p.Prepare(r.Context(), s); err != nil {
			// the message ends up in clowctl deploy's error: the plugin's own words
			http.Error(w, err.Error(), http.StatusUnprocessableEntity)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(out)
}

func (p *Plugin) serveLive(w http.ResponseWriter, r *http.Request) {
	var rel Release
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&rel); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if p.Live == nil {
		return
	}
	out := &flushWriter{w: w}
	if err := p.Live(r.Context(), rel, out); err != nil {
		// the status is sent: the error is the last line
		out.Write([]byte("! " + err.Error() + "\n"))
	}
}

func (p *Plugin) serveCLI(w http.ResponseWriter, r *http.Request) {
	var c CLICall
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&c); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	f := &frames{w: w, enc: json.NewEncoder(w)}
	code := p.CLI(r.Context(), c, f.writer(false), f.writer(true))
	f.send(CLIFrame{Exit: &code})
}

// frames writes CLI output as NDJSON, a frame per write.
type frames struct {
	mu  sync.Mutex
	w   http.ResponseWriter
	enc *json.Encoder
}

func (f *frames) send(fr CLIFrame) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.enc.Encode(fr)
	if fl, ok := f.w.(http.Flusher); ok {
		fl.Flush()
	}
}

type frameWriter struct {
	f      *frames
	stderr bool
}

func (f *frames) writer(stderr bool) io.Writer { return frameWriter{f, stderr} }

func (fw frameWriter) Write(b []byte) (int, error) {
	if fw.stderr {
		fw.f.send(CLIFrame{Err: string(b)})
	} else {
		fw.f.send(CLIFrame{Out: string(b)})
	}
	return len(b), nil
}

// flushWriter sends every write at once, so a long hook's progress shows as it happens.
type flushWriter struct {
	mu sync.Mutex
	w  http.ResponseWriter
}

func (f *flushWriter) Write(b []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, err := f.w.Write(b)
	if fl, ok := f.w.(http.Flusher); ok {
		fl.Flush()
	}
	return n, err
}

// ReadLines calls fn with each line of r, without its newline, until r ends.
func ReadLines(r io.Reader, fn func(string)) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		fn(sc.Text())
	}
	return sc.Err()
}
