package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"

	"github.com/veksa/clowdr/internal/auth"
	"github.com/veksa/clowdr/internal/deploy"
	"github.com/veksa/clowdr/internal/ingress"
	"github.com/veksa/clowdr/internal/plugin"
	"github.com/veksa/clowdr/internal/runtime"
	"github.com/veksa/clowdr/internal/spec"
	"github.com/veksa/clowdr/internal/store"
	"github.com/veksa/clowdr/pluginsdk"
)

// PluginRequest installs or upgrades a server plugin (clowctl plugin install).
type PluginRequest struct {
	Name string `json:"name"`
	// Image is any reference docker can pull, or clowdr.local/plugin/<name>:<tag> for an image
	// pushed to this server's registry; empty for an official plugin, which the server picks.
	Image  string   `json:"image"`
	Grants []string `json:"grants,omitempty"`
	Memory int64    `json:"memory"`
	// Reserve is what the plugin counts against the server (clowctl plugin install --reserve);
	// 0 is its manifest's, or Memory.
	Reserve int64             `json:"reserve,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
}

// prepare runs the deploy hooks' prepare of the plugins sp names; a server without the plugin
// host refuses a spec that names any.
func (s *Server) prepare(ctx context.Context, project string, sp spec.Service) (spec.Service, error) {
	if s.Plugins == nil {
		if len(sp.Plugins) > 0 {
			return sp, fmt.Errorf("service %s has a plugins block, and this server runs no plugins", sp.Name)
		}
		return sp, nil
	}
	return s.Plugins.Prepare(ctx, project, sp)
}

// live runs the deploy hooks' live of the plugins rel's spec names.
func (s *Server) live(ctx context.Context, project string, rel store.Release, rollback, skip bool, p deploy.Progress) {
	if s.Plugins == nil || skip {
		return
	}
	s.Plugins.Live(ctx, project, rel, rollback, p)
}

// pluginCLI runs clowctl <plugin> <args…> in the plugin, for the project of the URL, and
// streams its NDJSON frames back.
func (s *Server) pluginCLI(w http.ResponseWriter, r *http.Request) {
	var req PluginCLIRequest
	if !decode(w, r, &req) {
		return
	}
	p, project, name := principal(r), r.PathValue("project"), r.PathValue("plugin")
	services, err := s.Plugins.HookServices(project, name)
	if err != nil {
		writeErr(w, errStatus(err), err.Error())
		return
	}
	call := pluginsdk.CLICall{Args: req.Args, Project: project, Env: p.Env, Admin: p.Admin, Services: services}
	body, err := s.Plugins.CLI(r.Context(), name, call)
	if err != nil {
		// no such plugin, or one that did not wake or answer
		writeErr(w, statusOr(err, http.StatusBadGateway), err.Error())
		return
	}
	defer body.Close()
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(200)
	fl, _ := w.(http.Flusher)
	pluginsdk.ReadLines(body, func(line string) {
		io.WriteString(w, line+"\n")
		if fl != nil {
			fl.Flush()
		}
	})
}

// tokenName names the token of a request for a plugin's audit log: admin:<id> or
// <project>/<env>:<id>.
func tokenName(p auth.Principal) string {
	if p.Admin {
		return "admin:" + p.TokenID
	}
	return p.Project + "/" + p.Env + ":" + p.TokenID
}

// PluginCLIRequest is a run of clowctl <plugin> <args…>.
type PluginCLIRequest struct {
	Args []string `json:"args"`
}

func (s *Server) registerPlugins(mux *http.ServeMux, a, admin func(string, http.HandlerFunc)) {
	if s.Plugins == nil {
		return
	}
	admin("GET /v1/plugins", s.listPlugins)
	admin("POST /v1/plugins", s.installPlugin)
	admin("DELETE /v1/plugins/{name}", s.uninstallPlugin)
	admin("POST /v1/plugins/{name}/restart", s.restartPlugin)
	admin("POST /v1/plugins/{name}/upgrade", s.upgradePlugin)
	admin("GET /v1/plugins/history", s.pluginHistory)
	admin("GET /v1/plugins/{name}/logs", s.pluginLogs)
	// The routes of plugins themselves: any method, the rest of the path is the plugin's.
	admin("/v1/x/{plugin}/{rest...}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("plugin")
		s.Plugins.Serve(w, r, plugin.Call{Plugin: name, Kind: pluginsdk.RouteAdmin, Prefix: "/v1/x/" + name, Admin: true, Principal: tokenName(principal(r))})
	})
	a("POST /v1/projects/{project}/plugins/{plugin}/cli", s.pluginCLI)
	a("/v1/projects/{project}/x/{plugin}/{rest...}", func(w http.ResponseWriter, r *http.Request) {
		p, project, name := principal(r), r.PathValue("project"), r.PathValue("plugin")
		s.Plugins.Serve(w, r, plugin.Call{Plugin: name, Kind: pluginsdk.RouteProject, Prefix: "/v1/projects/" + project + "/x/" + name,
			Project: project, Env: p.Env, Admin: p.Admin, Principal: tokenName(p)})
	})
	mux.HandleFunc("/x/{plugin}/{rest...}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("plugin")
		s.Plugins.Serve(w, r, plugin.Call{Plugin: name, Kind: pluginsdk.RoutePublic, Prefix: "/x/" + name})
	})
	// The mounts of plugins at the root of the deploy host (/npm/): whatever no route of
	// clowdrd's own takes.
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		name, ok := s.Plugins.Mount(r.URL.Path)
		if !ok {
			http.NotFound(w, r)
			return
		}
		s.Plugins.Serve(w, r, plugin.Call{Plugin: name, Kind: pluginsdk.RoutePublic})
	})
	// A project's plugin route on its own domains (spec.Route.Plugin): nginx passes it here and
	// nobody else can, so the project in the path is the one whose domain the client asked.
	mux.HandleFunc(ingress.PluginRoutePrefix+"{project}/{plugin}/{rest...}", func(w http.ResponseWriter, r *http.Request) {
		if !ingress.FromPluginRoute(r) {
			http.NotFound(w, r)
			return
		}
		project, name := r.PathValue("project"), r.PathValue("plugin")
		s.Plugins.Serve(w, r, plugin.Call{Plugin: name, Kind: pluginsdk.RoutePublic, Prefix: ingress.PluginRoutePrefix + project + "/" + name,
			Outside: r.Header.Get(pluginsdk.HeaderPrefix), Project: project})
	})
}

func (s *Server) listPlugins(w http.ResponseWriter, r *http.Request) {
	ls, err := s.Plugins.List(r.Context())
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, ls)
}

func (s *Server) installPlugin(w http.ResponseWriter, r *http.Request) {
	var req PluginRequest
	if !decode(w, r, &req) {
		return
	}
	if s.MovePending != nil && s.MovePending(req.Name) {
		// installed now, it would start with data of its own, and the move never goes over that
		writeErr(w, http.StatusConflict, fmt.Sprintf("data of an older clowdrd is still to move into the %s plugin, and clowdrd installs it with that data: clowctl platform status says why it has not yet (it tries again within minutes, and at a restart of clowdrd)", req.Name))
		return
	}
	p := store.Plugin{Name: req.Name, Image: req.Image, Grants: req.Grants, Memory: req.Memory, Reserve: req.Reserve, Env: req.Env}
	if req.Image == "" {
		p = s.Plugins.Official(p)
	}
	m, err := s.Plugins.Install(actorCtx(r), p)
	if err != nil {
		if p.Official {
			err = fmt.Errorf("official plugin %s (%s): %w; another plugin needs --image or --push", req.Name, p.Image, err)
		}
		writeErr(w, errStatus(err), err.Error())
		return
	}
	s.Log.Info("plugin installed", "plugin", req.Name, "version", m.Version, "image", p.Image, "by", principal(r).Name())
	writeJSON(w, 200, m)
}

func (s *Server) uninstallPlugin(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := s.Plugins.Uninstall(actorCtx(r), name, r.URL.Query().Get("purge") == "1"); err != nil {
		writeErr(w, errStatus(err), err.Error())
		return
	}
	s.Log.Info("plugin removed", "plugin", name, "by", principal(r).Name())
	w.WriteHeader(http.StatusNoContent)
}

// PluginUpgradeRequest upgrades an installed plugin: from Image ("" = the reference it was
// installed from, pulled again), with Grants added to the ones it has.
type PluginUpgradeRequest struct {
	Image  string   `json:"image,omitempty"`
	Grants []string `json:"grants,omitempty"`
}

func (s *Server) upgradePlugin(w http.ResponseWriter, r *http.Request) {
	var req PluginUpgradeRequest
	if !decode(w, r, &req) {
		return
	}
	name := r.PathValue("name")
	m, err := s.Plugins.Upgrade(actorCtx(r), name, req.Image, req.Grants)
	switch {
	case errors.Is(err, plugin.ErrUpToDate):
		writeErr(w, http.StatusConflict, err.Error())
		return
	case err != nil:
		writeErr(w, errStatus(err), err.Error())
		return
	}
	s.Log.Info("plugin upgraded", "plugin", name, "version", m.Version, "by", principal(r).Name())
	writeJSON(w, 200, m)
}

// actorCtx marks what a request does to the plugins as done by its token (the plugin log).
func actorCtx(r *http.Request) context.Context {
	return plugin.WithActor(r.Context(), principal(r).Name())
}

// pluginHistory is the plugin log, newest first: ?plugin= one plugin, ?n= how many (default 50).
func (s *Server) pluginHistory(w http.ResponseWriter, r *http.Request) {
	n := 50
	if v := r.URL.Query().Get("n"); v != "" {
		var err error
		if n, err = strconv.Atoi(v); err != nil || n < 1 {
			writeErr(w, 400, "bad n")
			return
		}
	}
	es, err := s.Plugins.History(r.URL.Query().Get("plugin"), n)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if es == nil {
		es = []store.PluginEvent{}
	}
	writeJSON(w, 200, es)
}

func (s *Server) restartPlugin(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	m, err := s.Plugins.Restart(actorCtx(r), name)
	if err != nil {
		writeErr(w, errStatus(err), err.Error())
		return
	}
	s.Log.Info("plugin restarted", "plugin", name, "version", m.Version, "by", principal(r).Name())
	writeJSON(w, 200, m)
}

// pluginLogs streams the plugin container's output as plain lines.
func (s *Server) pluginLogs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	tail := q.Get("tail")
	if tail == "" {
		tail = "100"
	} else if _, err := strconv.Atoi(tail); err != nil && tail != "all" {
		writeErr(w, 400, "bad tail")
		return
	}
	rc, err := s.Plugins.Logs(r.Context(), r.PathValue("name"), q.Get("follow") == "1", tail)
	if err != nil {
		writeErr(w, statusOr(err, http.StatusInternalServerError), err.Error())
		return
	}
	defer rc.Close()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(200)
	flusher, _ := w.(http.Flusher)
	var mu sync.Mutex
	runtime.Demux(rc, func(_ bool, line string) {
		mu.Lock()
		defer mu.Unlock()
		fmt.Fprintln(w, line)
		if flusher != nil {
			flusher.Flush()
		}
	})
}
