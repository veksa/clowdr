package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/veksa/clowdr/internal/plugin"
	"github.com/veksa/clowdr/internal/store"
	"github.com/veksa/clowdr/pluginsdk"
)

// devPlugin serves a plugin on a socket, the way clowdrd --plugin-dev finds one, and answers
// every route with what it saw.
func devPlugin(t *testing.T, caps ...string) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "cp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "p.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/_clowdr/manifest":
			json.NewEncoder(w).Encode(pluginsdk.Manifest{Name: "ota", Version: "1.2.0", API: pluginsdk.API, Capabilities: caps})
		case "/_clowdr/events":
		default:
			json.NewEncoder(w).Encode(map[string]string{
				"path": r.URL.Path, "project": r.Header.Get(pluginsdk.HeaderProject), "env": r.Header.Get(pluginsdk.HeaderEnv),
				"auth": r.Header.Get("Authorization"), "prefix": r.Header.Get(pluginsdk.HeaderPrefix),
			})
		}
	})}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	return sock
}

func TestPluginRoutes(t *testing.T) {
	e := newEnv(t)
	e.api.Plugins = &plugin.Host{Docker: e.d, Store: e.st, Log: e.api.Log, Dev: map[string]string{"ota": devPlugin(t, pluginsdk.CapPublic, pluginsdk.CapProject)}}
	e.api.Plugins.Start(context.Background())
	srv := newServer(t, e.api)
	admin := NewClient(srv.URL, e.admin.Token, "")
	shopTok := e.projectClient(t, "shop").Token
	e.projectClient(t, "blog")
	shop := NewClient(srv.URL, shopTok, "")
	ctx := context.Background()

	var got map[string]string
	if err := NewClient(srv.URL, "", "").Do(ctx, "GET", "/x/ota/manifest", nil, &got); err != nil || got["path"] != "/public/manifest" || got["prefix"] != "/x/ota" {
		t.Fatalf("public route: %v %v", got, err)
	}
	if err := shop.Do(ctx, "POST", "/v1/projects/shop/x/ota/updates", map[string]int{}, &got); err != nil ||
		got["path"] != "/projects/shop/updates" || got["project"] != "shop" || got["env"] != "prod" || got["auth"] != "" {
		t.Fatalf("project route: %v %v", got, err)
	}
	var se *StatusError
	if err := shop.Do(ctx, "GET", "/v1/projects/blog/x/ota/updates", nil, nil); !errors.As(err, &se) || se.Status != 403 {
		t.Fatalf("another project's route: %v", err)
	}
	if err := shop.Do(ctx, "GET", "/v1/x/ota/all", nil, nil); !errors.As(err, &se) || se.Status != 403 {
		t.Fatalf("admin route with a project token: %v", err)
	}
	if err := admin.Do(ctx, "GET", "/v1/x/ota/all", nil, nil); !errors.As(err, &se) || se.Status != 404 {
		t.Fatalf("admin route of a plugin without one: %v", err)
	}

	// A project's plugin route: only nginx's plugin-route location reaches /_plugin/.
	h := e.api.Handler()
	viaNginx := func(via string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "/_plugin/shop/ota/manifest", nil)
		r.RemoteAddr = "@"
		r.Header.Set("X-Clowdr-Via", via)
		r.Header.Set("X-Forwarded-Prefix", "/_ota")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	w := viaNginx("plugin-route")
	json.Unmarshal(w.Body.Bytes(), &got)
	if w.Code != 200 || got["path"] != "/public/manifest" || got["project"] != "shop" || got["prefix"] != "/_ota" {
		t.Fatalf("plugin route: %d %s", w.Code, w.Body)
	}
	if w := viaNginx("deploy-host"); w.Code != 404 {
		t.Fatalf("/_plugin/ from the deploy host: %d", w.Code)
	}
	if w := viaNginx(""); w.Code != 404 {
		t.Fatalf("/_plugin/ from another location: %d", w.Code)
	}

	var ls []plugin.Status
	if err := admin.Do(ctx, "GET", "/v1/plugins", nil, &ls); err != nil || len(ls) != 1 || ls[0].State != "dev" || ls[0].Version != "1.2.0" {
		t.Fatalf("list: %+v %v", ls, err)
	}
	var st PlatformStatus
	if err := admin.Do(ctx, "GET", "/v1/platform/status", nil, &st); err != nil || len(st.Plugins) != 1 {
		t.Fatalf("status: %+v %v", st.Plugins, err)
	}
	var v Version
	if err := shop.Do(ctx, "GET", "/v1/version", nil, &v); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, f := range v.Features {
		found = found || f == FeaturePluginHost
	}
	if !found {
		t.Fatalf("features %v", v.Features)
	}
	if err := admin.Do(ctx, "POST", "/v1/plugins", PluginRequest{Name: "ota", Image: "x", Memory: 1}, nil); !errors.As(err, &se) || se.Status != 400 {
		t.Fatalf("install over a developer plugin: %v", err)
	}
	if err := admin.Do(ctx, "POST", "/v1/plugins", PluginRequest{Name: "mine"}, nil); !errors.As(err, &se) || se.Status != 400 || !strings.Contains(se.Error(), "official plugin mine (clowdr.local/plugin-mine:") {
		t.Fatalf("install of an unknown name without an image: %v", err)
	}
	// data of an older clowdrd still to move into it: clowdrd installs that plugin itself
	e.api.MovePending = func(name string) bool { return name == "npm" }
	if err := admin.Do(ctx, "POST", "/v1/plugins", PluginRequest{Name: "npm"}, nil); !errors.As(err, &se) || se.Status != 409 || !strings.Contains(se.Error(), "still to move") {
		t.Fatalf("install while its data is to move: %v", err)
	}
	e.api.MovePending = nil
	var ps PlatformStatus
	if err := admin.Do(ctx, "GET", "/v1/platform/status", nil, &ps); err != nil || ps.Deliverers == nil || len(ps.Deliverers) != 0 {
		t.Fatalf("deliverers %+v %v", ps.Deliverers, err)
	}
	rc, err := admin.Raw(ctx, "GET", "/v1/plugins/none/logs")
	if err == nil {
		io.Copy(io.Discard, rc)
		rc.Close()
		t.Fatal("logs of an unknown plugin")
	}
}

func newServer(t *testing.T, s *Server) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return srv
}

// TestVersionListsInstalledPlugins: a plugin that is installed but not up (clowdrd starting, the
// plugin down) is one the server has: its commands get its answer, not "install it".
func TestVersionListsInstalledPlugins(t *testing.T) {
	e := newEnv(t)
	e.api.Plugins = &plugin.Host{Docker: e.d, Store: e.st, Log: e.api.Log}
	if err := e.st.PutPlugin(store.Plugin{Name: "analytics", Image: "x", Memory: 1 << 20}); err != nil {
		t.Fatal(err)
	}
	srv := newServer(t, e.api)
	var v Version
	if err := NewClient(srv.URL, e.admin.Token, "").Do(context.Background(), "GET", "/v1/version", nil, &v); err != nil {
		t.Fatal(err)
	}
	if strings.Join(v.Plugins, ",") != "analytics" {
		t.Fatalf("plugins %v", v.Plugins)
	}
}

// TestPluginUpgradeAndHistoryAnswers: an official plugin on clowdrd's version is a conflict, an
// unknown one not found; the history takes a positive n and is a list, empty or not.
func TestPluginUpgradeAndHistoryAnswers(t *testing.T) {
	e := newEnv(t)
	h := &plugin.Host{Docker: e.d, Store: e.st, Log: e.api.Log, Version: "0.10.0"}
	e.api.Plugins = h
	p := h.Official(store.Plugin{Name: "telegram", Memory: 1 << 20})
	p.Version = "0.10.0"
	if err := e.st.PutPlugin(p); err != nil {
		t.Fatal(err)
	}
	srv := newServer(t, e.api)
	admin := NewClient(srv.URL, e.admin.Token, "")
	ctx := context.Background()
	status := func(err error) int {
		var se *StatusError
		if errors.As(err, &se) {
			return se.Status
		}
		return 0
	}
	if err := admin.Do(ctx, "POST", "/v1/plugins/telegram/upgrade", PluginUpgradeRequest{}, nil); status(err) != http.StatusConflict {
		t.Fatalf("up to date: %v", err)
	}
	if err := admin.Do(ctx, "POST", "/v1/plugins/none/upgrade", PluginUpgradeRequest{}, nil); status(err) != http.StatusNotFound {
		t.Fatalf("unknown: %v", err)
	}
	if err := admin.Do(ctx, "GET", "/v1/plugins/history?n=0", nil, nil); status(err) != http.StatusBadRequest {
		t.Fatalf("n=0: %v", err)
	}
	var es []store.PluginEvent
	if err := admin.Do(ctx, "GET", "/v1/plugins/history?plugin=telegram&n=5", nil, &es); err != nil || es == nil {
		t.Fatalf("history %v %v", es, err)
	}
}
