// Package fake provides in-memory docker, prober and nginx for tests.
package fake

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/veksa/clowdr/internal/runtime"
)

type Container struct {
	Config     runtime.ContainerConfig
	Running    bool
	Restarting bool // in Docker's restart backoff; Running stays true, as Docker reports it
	Exit       int
	OOM        bool
	job        *Job
}

// Job makes containers of an image one-off runs, like a migrate image: they print Output and
// exit with Exit instead of staying up.
type Job struct {
	Output []string
	Exit   int
	OOM    bool
	// Hold keeps the container running until it is closed (nil: it exits right away); a
	// container held past a timeout is stopped by the caller.
	Hold chan struct{}
}

type Docker struct {
	// IP, when set, is the address of every container: a test server answers for them. Without it
	// a container's address is its name.
	IP       string
	mu       sync.Mutex
	ByName   map[string]*Container
	Local    map[string]bool // local images
	Removed  []string
	MemTotal int64
	Vols     map[string]map[string]string // volume name → labels
	Networks map[string][]string          // network → connected containers
	// StartedIn records, per container, the networks it was connected to when it last started:
	// the names a process that resolves at startup (nginx) can see.
	StartedIn map[string][]string
	// ConnectErr makes NetworkConnect to these networks fail, as when Docker runs out of
	// address pools.
	ConnectErr map[string]error
	// ExecFn answers Exec; nil = empty output, exit 0. Execs records every call.
	ExecFn func(container string, cmd []string) (string, int, error)
	Execs  []string
	// StartErr makes ContainerStart fail, as when another process holds a published port.
	StartErr error
	// Crash makes containers of these images exit right after start.
	Crash map[string]bool
	// NoPull makes pulls of these references fail, as for images that exist only locally.
	NoPull map[string]bool
	// InspectErr makes ContainerInspect fail, as when Docker does not answer.
	InspectErr error
	// Jobs makes containers of these images one-off runs; Ran records the config of every
	// job container started, since they are gone once they have run.
	Jobs map[string]*Job
	Ran  []runtime.ContainerConfig
	// Users is the USER of these images (ImageInspect); others run as root.
	Users map[string]string
	// VolumeRoot holds the folders VolumeInspect gives volumes; "" gives none.
	VolumeRoot string
	// ImageLabels are the labels of local images, by reference.
	ImageLabels map[string]map[string]string
	// Entrypoints are the entrypoints of loaded images, by reference.
	Entrypoints map[string][]string
}

func NewDocker() *Docker {
	return &Docker{ByName: map[string]*Container{}, Local: map[string]bool{}, Crash: map[string]bool{}, NoPull: map[string]bool{},
		Vols: map[string]map[string]string{}, Networks: map[string][]string{}, StartedIn: map[string][]string{},
		ConnectErr: map[string]error{}, Jobs: map[string]*Job{}, Users: map[string]string{}, ImageLabels: map[string]map[string]string{},
		Entrypoints: map[string][]string{}}
}

func (f *Docker) Info(context.Context) (runtime.Info, error) {
	return runtime.Info{MemTotal: f.MemTotal}, nil
}

func (f *Docker) ImageInspect(_ context.Context, ref string) (runtime.ImageInspect, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.Local[ref] {
		return runtime.ImageInspect{}, &runtime.APIError{Status: 404}
	}
	ii := runtime.ImageInspect{ID: ref}
	ii.Config.User = f.Users[ref]
	ii.Config.Labels = f.ImageLabels[ref]
	return ii, nil
}

func (f *Docker) ImagePull(_ context.Context, ref string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.NoPull[ref] {
		return &runtime.APIError{Status: 404, Message: "pull access denied for " + ref}
	}
	f.Local[ref] = true
	return nil
}

// ImageLoad reads a `docker save` archive and keeps its images with their labels, user and
// entrypoint (Entrypoints).
func (f *Docker) ImageLoad(_ context.Context, archive io.Reader) error {
	files := map[string][]byte{}
	tr := tar.NewReader(archive)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		} else if err != nil {
			return err
		}
		if h.Name == "manifest.json" || strings.HasSuffix(h.Name, ".json") {
			b, err := io.ReadAll(tr)
			if err != nil {
				return err
			}
			files[h.Name] = b
		} else if _, err := io.Copy(io.Discard, tr); err != nil {
			return err
		}
	}
	var manifest []struct {
		Config   string
		RepoTags []string
	}
	if err := json.Unmarshal(files["manifest.json"], &manifest); err != nil || len(manifest) == 0 {
		return fmt.Errorf("load: no manifest.json: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, m := range manifest {
		var c struct {
			Config struct {
				User       string
				Entrypoint []string
				Labels     map[string]string
			}
		}
		if err := json.Unmarshal(files[m.Config], &c); err != nil {
			return fmt.Errorf("load: config %s: %w", m.Config, err)
		}
		for _, ref := range m.RepoTags {
			f.Local[ref] = true
			f.Users[ref] = c.Config.User
			f.ImageLabels[ref] = c.Config.Labels
			f.Entrypoints[ref] = c.Config.Entrypoint
		}
	}
	return nil
}

func (f *Docker) ImageRemove(_ context.Context, ref string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.Local, ref)
	f.Removed = append(f.Removed, ref)
	return nil
}

func (f *Docker) ImageTag(_ context.Context, ref, target string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.Local[ref] {
		return &runtime.APIError{Status: 404, Message: "no such image"}
	}
	f.Local[target] = true
	return nil
}

func (f *Docker) ContainerCreate(_ context.Context, c runtime.ContainerConfig) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.ByName[c.Name]; ok {
		return "", &runtime.APIError{Status: 409, Message: "name in use"}
	}
	f.ByName[c.Name] = &Container{Config: c}
	return c.Name, nil
}

func (f *Docker) ContainerStart(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.ByName[id]
	if !ok {
		return &runtime.APIError{Status: 404}
	}
	if f.StartErr != nil {
		return f.StartErr
	}
	c.Running = !f.Crash[c.Config.Image]
	if !c.Running {
		c.Exit = 1
	}
	if j := f.Jobs[c.Config.Image]; j != nil {
		c.job = j
		c.Running, c.Exit, c.OOM = j.Hold != nil, j.Exit, j.OOM
		f.Ran = append(f.Ran, c.Config)
	}
	var nets []string
	for n, members := range f.Networks {
		if slices.Contains(members, id) {
			nets = append(nets, n)
		}
	}
	sort.Strings(nets)
	f.StartedIn[id] = nets
	return nil
}

func (f *Docker) ContainerStop(_ context.Context, id string, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c, ok := f.ByName[id]; ok {
		c.Running = false
	}
	return nil
}

// ContainerRemove also drops the container's network endpoints, as Docker does.
func (f *Docker) ContainerRemove(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.ByName, id)
	for n, members := range f.Networks {
		f.Networks[n] = slices.DeleteFunc(members, func(c string) bool { return c == id })
	}
	return nil
}

func (f *Docker) ContainerInspect(_ context.Context, id string) (runtime.ContainerInspect, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.InspectErr != nil {
		return runtime.ContainerInspect{}, f.InspectErr
	}
	c, ok := f.ByName[id]
	if !ok {
		return runtime.ContainerInspect{}, &runtime.APIError{Status: 404, Message: "no such container"}
	}
	var ci runtime.ContainerInspect
	ci.Name = "/" + id
	ci.Config.Image = c.Config.Image
	ci.Config.Labels = c.Config.Labels
	if c.job != nil && c.Running {
		select {
		case <-c.job.Hold:
			c.Running = false
		default:
		}
	}
	ci.State.Running = c.Running
	ci.State.OOMKilled = c.OOM
	ci.State.Restarting = c.Restarting
	ci.State.ExitCode = c.Exit
	switch {
	case c.Restarting:
		ci.State.Status = "restarting"
	case c.Running:
		ci.State.Status = "running"
	default:
		ci.State.Status = "exited"
	}
	ci.NetworkSettings.Networks = map[string]struct {
		IPAddress string
		Aliases   []string
	}{c.Config.Network: {IPAddress: f.addr(id)}}
	for n, members := range f.Networks {
		if slices.Contains(members, id) {
			ci.NetworkSettings.Networks[n] = struct {
				IPAddress string
				Aliases   []string
			}{IPAddress: f.addr(id)}
		}
	}
	return ci, nil
}

// ContainerLogs returns one stdout line in docker's multiplexed format; a job's Output, held
// open while the job is.
func (f *Docker) ContainerLogs(ctx context.Context, id string, _ bool, _ string, _ time.Time) (io.ReadCloser, error) {
	f.mu.Lock()
	c := f.ByName[id]
	f.mu.Unlock()
	if c == nil || c.job == nil {
		return io.NopCloser(strings.NewReader(frame("hello from " + id))), nil
	}
	var b strings.Builder
	for _, l := range c.job.Output {
		b.WriteString(frame(l))
	}
	if c.job.Hold == nil {
		return io.NopCloser(strings.NewReader(b.String())), nil
	}
	pr, pw := io.Pipe()
	go func() {
		pw.Write([]byte(b.String()))
		select {
		case <-c.job.Hold:
		case <-ctx.Done():
		}
		pw.Close()
	}()
	return pr, nil
}

func frame(l string) string {
	line := "2026-01-01T00:00:00Z " + l + "\n"
	n := len(line)
	return string([]byte{1, 0, 0, 0, byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)}) + line
}

// AddImage makes ref available locally.
func (f *Docker) AddImage(ref string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Local[ref] = true
}

// SetJob makes containers of ref one-off runs (see Jobs).
func (f *Docker) SetJob(ref string, j *Job) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Jobs[ref] = j
}

// JobRuns returns the configs of the job containers started so far.
func (f *Docker) JobRuns() []runtime.ContainerConfig {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.Ran)
}

func (f *Docker) Containers(_ context.Context, labels ...string) ([]runtime.ContainerSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []runtime.ContainerSummary
	for name, c := range f.ByName {
		if !matches(c.Config.Labels, labels) {
			continue
		}
		state := "exited"
		if c.Running {
			state = "running"
		}
		out = append(out, runtime.ContainerSummary{ID: name, Names: []string{"/" + name}, State: state, Image: c.Config.Image, Labels: c.Config.Labels})
	}
	return out, nil
}

func (f *Docker) RunningWith(prefix string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for n, c := range f.ByName {
		if strings.HasPrefix(n, prefix) && c.Running {
			out = append(out, n)
		}
	}
	return out
}

func (f *Docker) addr(id string) string {
	if f.IP != "" {
		return f.IP
	}
	return id
}

// Prober: a container is healthy unless its image is in sick.
type Prober struct {
	D    *Docker
	Sick map[string]bool
}

// SetSick makes containers of image fail their health checks from now on.
func (p Prober) SetSick(image string) {
	p.D.mu.Lock()
	defer p.D.mu.Unlock()
	p.Sick[image] = true
}

func (p Prober) Probe(_ context.Context, u string) error {
	pu, _ := url.Parse(u)
	name := pu.Hostname()
	p.D.mu.Lock()
	defer p.D.mu.Unlock()
	c := p.D.ByName[name]
	if name == p.D.IP {
		for _, other := range p.D.ByName {
			if other.Running {
				c = other
			}
		}
	}
	if c == nil || p.Sick[c.Config.Image] {
		return errors.New("connection refused")
	}
	return nil
}

type Nginx struct {
	Reloads  int
	TestErr  error  // makes the config check fail
	OnReload func() // called on every reload, e.g. to see what nginx would load
}

func (n *Nginx) Test(context.Context) (string, error) { return "", n.TestErr }
func (n *Nginx) Reload(context.Context) error {
	n.Reloads++
	if n.OnReload != nil {
		n.OnReload()
	}
	return nil
}

func (f *Docker) NetworkEnsure(context.Context, string, map[string]string) error { return nil }

func (f *Docker) NetworkConnect(_ context.Context, network, container string, _ []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.ConnectErr[network]; err != nil {
		return err
	}
	if !slices.Contains(f.Networks[network], container) {
		f.Networks[network] = append(f.Networks[network], container)
	}
	return nil
}

func (f *Docker) NetworkDisconnect(_ context.Context, network, container string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Networks[network] = slices.DeleteFunc(f.Networks[network], func(c string) bool { return c == container })
	return nil
}

func (f *Docker) NetworkRemove(_ context.Context, network string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.Networks[network]) > 0 {
		return &runtime.APIError{Status: 403, Message: "network has active endpoints"}
	}
	delete(f.Networks, network)
	return nil
}

func (f *Docker) VolumeEnsure(_ context.Context, name string, labels map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	old, ok := f.Vols[name]
	if !ok {
		f.Vols[name] = labels
		return nil
	}
	return runtime.CheckVolumeLabels(runtime.Volume{Name: name, Labels: old}, labels)
}

func (f *Docker) Volumes(_ context.Context, labels ...string) ([]runtime.Volume, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []runtime.Volume
	for name, vl := range f.Vols {
		if matches(vl, labels) {
			out = append(out, runtime.Volume{Name: name, Labels: vl})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// VolumeInspect gives a volume a folder under VolumeRoot, made on first use.
func (f *Docker) VolumeInspect(_ context.Context, name string) (runtime.Volume, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	vl, ok := f.Vols[name]
	if !ok {
		return runtime.Volume{}, &runtime.APIError{Status: 404, Message: "no such volume"}
	}
	v := runtime.Volume{Name: name, Labels: vl}
	if f.VolumeRoot != "" {
		v.Mountpoint = filepath.Join(f.VolumeRoot, name)
		if err := os.MkdirAll(v.Mountpoint, 0o755); err != nil {
			return v, err
		}
	}
	return v, nil
}

func (f *Docker) VolumeRemove(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.Vols[name]; !ok {
		return &runtime.APIError{Status: 404, Message: "no such volume"}
	}
	delete(f.Vols, name)
	return nil
}

func (f *Docker) Exec(_ context.Context, id string, cmd []string) (string, int, error) {
	f.mu.Lock()
	f.Execs = append(f.Execs, id+": "+strings.Join(cmd, " "))
	fn := f.ExecFn
	f.mu.Unlock()
	if fn != nil {
		return fn(id, cmd)
	}
	return "", 0, nil
}

// Images lists local images whose tag matches reference (a glob like clowdr.local/*/*).
func (f *Docker) Images(_ context.Context, reference string) ([]runtime.ImageSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []runtime.ImageSummary
	for ref := range f.Local {
		repo := ref
		if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
			repo = ref[:i]
		}
		if ok, _ := path.Match(reference, repo); reference == "" || ok {
			out = append(out, runtime.ImageSummary{ID: ref, RepoTags: []string{ref}})
		}
	}
	return out, nil
}

func matches(have map[string]string, labels []string) bool {
	for _, l := range labels {
		k, v, hasV := strings.Cut(l, "=")
		if got, ok := have[k]; !ok || hasV && got != v {
			return false
		}
	}
	return true
}
