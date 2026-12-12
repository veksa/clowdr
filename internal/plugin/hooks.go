package plugin

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/veksa/clowdr/internal/spec"
	"github.com/veksa/clowdr/internal/store"
	"github.com/veksa/clowdr/pluginsdk"
)

// The deploy and CLI hooks (pluginsdk.CapDeploy, pluginsdk.CapCLI): clowdrd calls them for any
// plugin a service's deploy.yml names in its plugins block, and for clowctl <plugin>.

const (
	prepareTimeout = 30 * time.Second
	liveTimeout    = 2 * time.Minute
)

// hooked are the plugins s has a block for, in order.
func hooked(s spec.Service) []string {
	names := make([]string, 0, len(s.Plugins))
	for n := range s.Plugins {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// hookService is what a hook of plugin name is told about s.
func hookService(project, name string, s spec.Service) pluginsdk.Service {
	return pluginsdk.Service{Project: project, Name: s.Name, Domains: s.Domains, Config: s.Plugins[name]}
}

// Prepare runs the prepare hook of each plugin s has a block for, before s is deployed: a plugin
// that is not running with hooks:deploy, or that refuses its block, refuses the deploy. The
// routes they claim are added to s, so they go with the release.
func (h *Host) Prepare(ctx context.Context, project string, s spec.Service) (spec.Service, error) {
	names := hooked(s)
	if len(names) == 0 {
		return s, nil
	}
	s.Routes = slices.Clone(s.Routes)
	for _, name := range names {
		in, done, err := h.hook(ctx, name)
		if err != nil {
			return s, fmt.Errorf("service %s: plugins.%s: %w", s.Name, name, err)
		}
		var out pluginsdk.Prepared
		err = in.callJSON(ctx, prepareTimeout, pluginsdk.PathPrepare, hookService(project, name, s), &out)
		done()
		if err != nil {
			return s, fmt.Errorf("service %s: plugins.%s: %w", s.Name, name, err)
		}
		for _, r := range out.Routes {
			s.Routes = append(s.Routes, spec.Route{Path: r.Path, Exact: r.Exact, Plugin: name})
		}
	}
	return s, nil
}

// hook is the running instance of a plugin with hooks:deploy, for one call that done ends.
func (h *Host) hook(ctx context.Context, name string) (*instance, func(), error) {
	if in := h.instance(name); in != nil && !has(in.manifest, pluginsdk.CapDeploy) {
		return nil, nil, fmt.Errorf("plugin %s has no deploy hooks (%s)", name, pluginsdk.CapDeploy)
	}
	in, done, err := h.use(ctx, name)
	switch {
	case err != nil:
		return nil, nil, err
	case in == nil:
		return nil, nil, fmt.Errorf("plugin %s does not run on this server (clowctl plugin install %s, clowctl plugin ls)", name, name)
	}
	return in, done, nil
}

// Live runs the live hook of each plugin the release's spec has a block for, once it is live,
// and passes what they write to progress. Nothing here fails the release: a plugin that is gone
// or fails is a warning line.
func (h *Host) Live(ctx context.Context, project string, rel store.Release, rollback bool, progress func(format string, args ...any)) {
	for _, name := range hooked(rel.Spec) {
		in, done, err := h.hook(ctx, name)
		if err != nil {
			progress("! %s: %v", name, err)
			continue
		}
		r := pluginsdk.Release{Service: hookService(project, name, rel.Spec), ID: rel.ID, Version: rel.Version, Rollback: rollback}
		err = in.stream(ctx, liveTimeout, pluginsdk.PathLive, r, func(line string) { progress("%s: %s", name, line) })
		done()
		if err != nil {
			progress("! %s: %v", name, err)
		}
	}
}

// CLI runs clowctl <name> <args…> in plugin name; the answer is its NDJSON frames.
func (h *Host) CLI(ctx context.Context, name string, call pluginsdk.CLICall) (io.ReadCloser, error) {
	if in := h.instance(name); in == nil || !has(in.manifest, pluginsdk.CapCLI) {
		return nil, fmt.Errorf("no plugin %s with a command line runs on this server (clowctl plugin ls): %w", name, store.ErrNotFound)
	}
	in, done, err := h.use(ctx, name)
	if err != nil || in == nil {
		return nil, fmt.Errorf("plugin %s: %w", name, cmp.Or(err, errGone))
	}
	resp, err := in.do(ctx, pluginsdk.PathCLI, call)
	if err != nil {
		done()
		return nil, fmt.Errorf("plugin %s: %w", name, err)
	}
	return closeWith{resp.Body, done}, nil
}

// HookServices are the services of project with a block for plugin name, as deployed now.
func (h *Host) HookServices(project, name string) ([]pluginsdk.Service, error) {
	vs, err := h.Store.Services(project)
	if err != nil {
		return nil, err
	}
	var out []pluginsdk.Service
	for _, v := range vs {
		if _, ok := v.Spec.Plugins[name]; ok {
			out = append(out, hookService(project, name, v.Spec))
		}
	}
	return out, nil
}

// do posts body to path and returns a 2xx answer; any other is an error with the plugin's words.
func (in *instance) do(ctx context.Context, path string, body any) (*http.Response, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", "http://plugin"+path, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := in.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		if m := strings.TrimSpace(string(msg)); m != "" {
			return nil, fmt.Errorf("%s", m)
		}
		return nil, fmt.Errorf("%s", resp.Status)
	}
	return resp, nil
}

func (in *instance) callJSON(ctx context.Context, timeout time.Duration, path string, body, out any) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	resp, err := in.do(ctx, path, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
}

func (in *instance) stream(ctx context.Context, timeout time.Duration, path string, body any, line func(string)) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	resp, err := in.do(ctx, path, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return pluginsdk.ReadLines(resp.Body, line)
}
