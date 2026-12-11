package plugin

import (
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"

	"github.com/veksa/clowdr/internal/ingress"
)

// Route kinds: who may call it, and the path prefix the plugin sees it under.
const (
	RoutePublic  = "public"
	RouteProject = "project"
	RouteAdmin   = "admin"
)

var routeCaps = map[string]string{RoutePublic: CapPublic, RouteProject: CapProject, RouteAdmin: CapAdmin}

// Headers clowdrd sets on a request it passes to a plugin. A client's own X-Clowdr-* headers
// are dropped first, so a plugin can believe these.
const (
	HeaderRoute   = "X-Clowdr-Route"   // public | project | admin
	HeaderProject = "X-Clowdr-Project" // the project of a project route
	HeaderEnv     = "X-Clowdr-Env"     // the env of the project token, empty for an admin token
	HeaderAdmin   = "X-Clowdr-Admin"   // "1" when an admin token made the request
	// HeaderPrefix is the path the plugin's route has outside: "/x/ota" for public routes, so
	// a plugin can build the absolute URLs it hands out (with X-Forwarded-Host).
	HeaderPrefix = "X-Forwarded-Prefix"
)

// Call is one request clowdrd passes to a plugin.
type Call struct {
	Plugin string
	Kind   string // RoutePublic | RouteProject | RouteAdmin
	// Prefix is the part of the request path before the plugin's own path: "/x/ota" or
	// "/v1/projects/shop/x/ota".
	Prefix string
	// Outside is the prefix as the client sees it, when it differs from Prefix: the folder of
	// a project's plugin route ("/_ota"), where nginx passes it as /_plugin/shop/ota.
	Outside string
	Project string
	Env     string
	Admin   bool
}

// Serve passes r to the plugin. The plugin sees the path after c.Prefix under "/public",
// "/projects/<project>" or "/admin", so one kind of route never reaches the handlers of
// another; the token never reaches it.
func (h *Host) Serve(w http.ResponseWriter, r *http.Request, c Call) {
	in := h.instance(c.Plugin)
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
	if !in.manifest.Has(routeCaps[c.Kind]) {
		http.Error(w, "plugin "+c.Plugin+" has no "+c.Kind+" routes", http.StatusNotFound)
		return
	}
	rest := strings.TrimPrefix(r.URL.EscapedPath(), c.Prefix)
	if rest == r.URL.EscapedPath() {
		http.Error(w, "bad plugin path", http.StatusBadRequest)
		return
	}
	if rest == "" {
		rest = "/"
	}
	var base string
	switch c.Kind {
	case RoutePublic:
		base = "/public"
	case RouteProject:
		base = "/projects/" + c.Project
	default:
		base = "/admin"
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
			if c.Kind != RoutePublic {
				out.Header.Del("Authorization")
				out.Header.Del("Cookie")
			}
			out.Header.Set(HeaderRoute, c.Kind)
			if c.Project != "" {
				out.Header.Set(HeaderProject, c.Project)
			}
			if c.Env != "" {
				out.Header.Set(HeaderEnv, c.Env)
			}
			if c.Admin {
				out.Header.Set(HeaderAdmin, "1")
			}
			out.Header.Set("X-Forwarded-For", forwardedFor)
			out.Header.Set("X-Forwarded-Host", forwardedHost)
			out.Header.Set("X-Forwarded-Proto", "https")
			outside := c.Prefix
			if c.Outside != "" {
				outside = c.Outside
			}
			out.Header.Set(HeaderPrefix, outside)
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
