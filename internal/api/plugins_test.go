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
	"testing"

	"github.com/veksa/clowdr/internal/plugin"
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
			json.NewEncoder(w).Encode(plugin.Manifest{Name: "ota", Version: "1.2.0", API: plugin.API, Capabilities: caps})
		case "/_clowdr/events":
		default:
			json.NewEncoder(w).Encode(map[string]string{
				"path": r.URL.Path, "project": r.Header.Get(plugin.HeaderProject), "env": r.Header.Get(plugin.HeaderEnv),
				"auth": r.Header.Get("Authorization"),
			})
		}
	})}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	return sock
}

func TestPluginRoutes(t *testing.T) {
	e := newEnv(t)
	e.api.Plugins = &plugin.Host{Docker: e.d, Store: e.st, Log: e.api.Log, Dev: map[string]string{"ota": devPlugin(t, plugin.CapPublic, plugin.CapProject)}}
	e.api.Plugins.Start(context.Background())
	srv := newServer(t, e.api)
	admin := NewClient(srv.URL, e.admin.Token, "")
	shopTok := e.projectClient(t, "shop").Token
	e.projectClient(t, "blog")
	shop := NewClient(srv.URL, shopTok, "")
	ctx := context.Background()

	var got map[string]string
	if err := NewClient(srv.URL, "", "").Do(ctx, "GET", "/x/ota/manifest", nil, &got); err != nil || got["path"] != "/public/manifest" {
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
