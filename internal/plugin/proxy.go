package plugin

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"

	"github.com/veksa/clowdr/internal/auth"
	"github.com/veksa/clowdr/internal/ingress"

	"github.com/veksa/clowdr/pluginsdk"
)

var routeCaps = map[string]string{pluginsdk.RoutePublic: pluginsdk.CapPublic, pluginsdk.RouteProject: pluginsdk.CapProject, pluginsdk.RouteAdmin: pluginsdk.CapAdmin}

// Call is one request clowdrd passes to a plugin.
type Call struct {
	Plugin string
	Kind   string // pluginsdk.RoutePublic | pluginsdk.RouteProject | pluginsdk.RouteAdmin
	// Prefix is the part of the request path before the plugin's own path: "/x/ota" or
	// "/v1/projects/shop/x/ota".
	Prefix string
	// Outside is the prefix as the client sees it, when it differs from Prefix: the folder of
	// a project's plugin route ("/_ota"), where nginx passes it as /_plugin/shop/ota.
	Outside string
	Project string
	Env     string
	Admin   bool
	// Principal names the clowdr token of a project or admin request.
	Principal string
}

// Mount finds the plugin that serves the folder path is in (pluginsdk.CapMounts): a running one,
// or an installed one that is down, which Serve answers with a 503 (an npm client takes a 404
// for a package that does not exist).
func (h *Host) Mount(path string) (name string, ok bool) {
	h.mu.Lock()
	for n, in := range h.running {
		if has(in.manifest, pluginsdk.CapMounts) && underAny(path, in.manifest.Mounts) {
			h.mu.Unlock()
			return n, true
		}
	}
	h.mu.Unlock()
	ps, _ := h.Store.Plugins()
	for _, p := range ps {
		if underAny(path, p.Mounts) {
			return p.Name, true
		}
	}
	return "", false
}

func underAny(path string, folders []string) bool {
	return slices.ContainsFunc(folders, func(f string) bool { return strings.HasPrefix(path, f) })
}

// checkMountsFree refuses mounts another running plugin serves.
func (h *Host) checkMountsFree(name string, mounts []string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	for n, in := range h.running {
		if n == name {
			continue
		}
		for _, m := range mounts {
			if slices.Contains(in.manifest.Mounts, m) {
				return fmt.Errorf("plugin %s mounts %s, which plugin %s serves", name, m, n)
			}
		}
	}
	return nil
}

// Serve passes r to the plugin. The plugin sees the path after c.Prefix under "/public",
// "/projects/<project>" or "/admin", so one kind of route never reaches the handlers of
// another; a clowdr token never reaches it. A route of a kind the plugin was not granted is
// refused before a sleeping plugin is woken for it.
func (h *Host) Serve(w http.ResponseWriter, r *http.Request, c Call) {
	if p, err := h.Store.Plugin(c.Plugin); err == nil && !slices.Contains(p.Grants, routeCaps[c.Kind]) {
		http.Error(w, "plugin "+c.Plugin+" has no "+c.Kind+" routes", http.StatusNotFound)
		return
	}
	in, done, err := h.use(r.Context(), c.Plugin)
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	if in == nil {
		if _, err := h.Store.Plugin(c.Plugin); err != nil {
			if _, dev := h.Dev[c.Plugin]; !dev {
				http.Error(w, "no plugin "+c.Plugin, http.StatusNotFound)
				return
			}
		}
		http.Error(w, "plugin "+c.Plugin+" is not running", http.StatusServiceUnavailable)
		return
	}
	defer done()
	if !has(in.manifest, routeCaps[c.Kind]) {
		http.Error(w, "plugin "+c.Plugin+" has no "+c.Kind+" routes", http.StatusNotFound)
		return
	}
	rest := strings.TrimPrefix(r.URL.EscapedPath(), c.Prefix)
	if rest == r.URL.EscapedPath() && c.Prefix != "" { // a mount passes the path as is
		http.Error(w, "bad plugin path", http.StatusBadRequest)
		return
	}
	if rest == "" {
		rest = "/"
	}
	var base string
	switch c.Kind {
	case pluginsdk.RoutePublic:
		base = pluginsdk.PrefixPublic
	case pluginsdk.RouteProject:
		base = pluginsdk.PrefixProject + c.Project
	default:
		base = pluginsdk.PrefixAdmin
	}
	forwardedFor, forwardedHost := clientOf(r)
	rp := &httputil.ReverseProxy{
		Transport:     in.client.Transport,
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			out := pr.Out
			out.URL.Scheme, out.URL.Host = "http", "plugin"
			out.URL.Path, out.URL.RawPath = "", ""
			if p, err := url.PathUnescape(base + rest); err == nil {
				out.URL.Path, out.URL.RawPath = p, base+rest
			}
			out.Host = "plugin"
			for k := range out.Header {
				if strings.HasPrefix(http.CanonicalHeaderKey(k), "X-Clowdr-") {
					out.Header.Del(k)
				}
			}
			out.Header.Del(ingress.ViaHeader)
			// the client's address is the one clowdrd sets below, under no other name
			out.Header.Del("X-Real-Ip")
			out.Header.Del("Forwarded")
			if c.Kind != pluginsdk.RoutePublic || auth.Carries(out.Header.Get("Authorization")) {
				out.Header.Del("Authorization")
			}
			if c.Kind != pluginsdk.RoutePublic {
				out.Header.Del("Cookie")
			}
			out.Header.Set(pluginsdk.HeaderRoute, c.Kind)
			if c.Project != "" {
				out.Header.Set(pluginsdk.HeaderProject, c.Project)
			}
			if c.Env != "" {
				out.Header.Set(pluginsdk.HeaderEnv, c.Env)
			}
			if c.Admin {
				out.Header.Set(pluginsdk.HeaderAdmin, "1")
			}
			if c.Principal != "" && c.Kind != pluginsdk.RoutePublic {
				out.Header.Set(pluginsdk.HeaderPrincipal, c.Principal)
			}
			out.Header.Set("X-Forwarded-For", forwardedFor)
			out.Header.Set("X-Forwarded-Host", forwardedHost)
			out.Header.Set("X-Forwarded-Proto", "https")
			outside := c.Prefix
			if c.Outside != "" {
				outside = c.Outside
			}
			out.Header.Set(pluginsdk.HeaderPrefix, outside)
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			h.log().Warn("plugin request failed", "plugin", c.Plugin, "path", r.URL.Path, "err", err)
			http.Error(w, "plugin "+c.Plugin+" did not answer", http.StatusBadGateway)
		},
	}
	rp.ServeHTTP(w, r)
}

// clientOf returns the client address and the host it asked for. Only nginx's deploy-host
// location and plugin routes set headers clowdrd believes; a request on clowdrd's own listener
// is taken as is.
func clientOf(r *http.Request) (addr, host string) {
	if ingress.FromDeployHost(r) || ingress.FromPluginRoute(r) {
		return r.Header.Get("X-Forwarded-For"), r.Header.Get("X-Forwarded-Host")
	}
	addr, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		addr = r.RemoteAddr
	}
	return addr, r.Host
}
