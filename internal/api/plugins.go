package api

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/veksa/clowdr/internal/ingress"
	"github.com/veksa/clowdr/internal/plugin"
	"github.com/veksa/clowdr/internal/runtime"
	"github.com/veksa/clowdr/internal/store"
	"github.com/veksa/clowdr/pluginsdk"
)

// PluginRequest installs or upgrades a server plugin (clowctl plugin install).
type PluginRequest struct {
	Name string `json:"name"`
	// Image is any reference docker can pull, or clowdr.local/plugin/<name>:<tag> for an image
	// pushed to this server's registry; empty for an official plugin, which the server picks.
	Image  string            `json:"image"`
	Grants []string          `json:"grants,omitempty"`
	Memory int64             `json:"memory"`
	Env    map[string]string `json:"env,omitempty"`
}

// FeaturePluginHost is the server plugin host: /v1/plugins and /x/ (clowdrd 0.10.0).
const FeaturePluginHost = "plugin-host"

func (s *Server) registerPlugins(mux *http.ServeMux, a, admin func(string, http.HandlerFunc)) {
	if s.Plugins == nil {
		return
	}
	admin("GET /v1/plugins", s.listPlugins)
	admin("POST /v1/plugins", s.installPlugin)
	admin("DELETE /v1/plugins/{name}", s.uninstallPlugin)
	admin("POST /v1/plugins/{name}/restart", s.restartPlugin)
	admin("GET /v1/plugins/{name}/logs", s.pluginLogs)
	// The routes of plugins themselves: any method, the rest of the path is the plugin's.
	admin("/v1/x/{plugin}/{rest...}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("plugin")
		s.Plugins.Serve(w, r, plugin.Call{Plugin: name, Kind: pluginsdk.RouteAdmin, Prefix: "/v1/x/" + name, Admin: true})
	})
	a("/v1/projects/{project}/x/{plugin}/{rest...}", func(w http.ResponseWriter, r *http.Request) {
		p, project, name := principal(r), r.PathValue("project"), r.PathValue("plugin")
		s.Plugins.Serve(w, r, plugin.Call{Plugin: name, Kind: pluginsdk.RouteProject, Prefix: "/v1/projects/" + project + "/x/" + name,
			Project: project, Env: p.Env, Admin: p.Admin})
	})
	mux.HandleFunc("/x/{plugin}/{rest...}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("plugin")
		s.Plugins.Serve(w, r, plugin.Call{Plugin: name, Kind: pluginsdk.RoutePublic, Prefix: "/x/" + name})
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
	p := store.Plugin{Name: req.Name, Image: req.Image, Grants: req.Grants, Memory: req.Memory, Env: req.Env}
	if req.Image == "" {
		if !plugin.IsOfficial(req.Name) {
			writeErr(w, 400, fmt.Sprintf("%s is not an official plugin (%s): give --image or --push", req.Name, strings.Join(plugin.OfficialNames(), ", ")))
			return
		}
		p = s.Plugins.Official(p)
	}
	m, err := s.Plugins.Install(r.Context(), p)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	s.Log.Info("plugin installed", "plugin", req.Name, "version", m.Version, "image", p.Image, "by", principal(r).Name())
	writeJSON(w, 200, m)
}

func (s *Server) uninstallPlugin(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := s.Plugins.Uninstall(r.Context(), name, r.URL.Query().Get("purge") == "1"); err != nil {
		writeErr(w, errStatus(err), err.Error())
		return
	}
	s.Log.Info("plugin removed", "plugin", name, "by", principal(r).Name())
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) restartPlugin(w http.ResponseWriter, r *http.Request) {
	m, err := s.Plugins.Restart(r.Context(), r.PathValue("name"))
	if err != nil {
		writeErr(w, errStatus(err), err.Error())
		return
	}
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
		status := 500
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, runtime.ErrNotFound) {
			status = 404
		}
		writeErr(w, status, err.Error())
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
