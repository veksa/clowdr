package plugin

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/veksa/clowdr/internal/store"
	"github.com/veksa/clowdr/pluginsdk"
)

// TestMounts runs a plugin that mounts a top-level path of the deploy host: requests reach it
// with their path as is, a project or admin request tells it who made it, and a second plugin
// that asks for the same path does not start.
func TestMounts(t *testing.T) {
	dir, err := os.MkdirTemp("", "cp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	serve := func(name, file string) string {
		sock := filepath.Join(dir, file)
		echo := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, r.URL.EscapedPath()+" "+pluginsdk.Principal(r))
		})
		p := &pluginsdk.Plugin{Name: name, Version: "1.0.0", Public: echo, Admin: echo, Mounts: []string{"/reg/"}}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- p.Serve(ctx, sock) }()
		t.Cleanup(func() { cancel(); <-done })
		return sock
	}
	h, _, _ := newHost(t)
	h.Dev = map[string]string{"reg": serve("reg", "a.sock")}
	h.Start(context.Background())
	if n, ok := h.Mount("/reg/@a%2fb"); !ok || n != "reg" {
		t.Fatalf("mount: %q %v", n, ok)
	}
	if _, ok := h.Mount("/regx"); ok {
		t.Fatal("/regx matched the mount /reg/")
	}
	call := func(r *http.Request, c Call) string {
		w := httptest.NewRecorder()
		h.Serve(w, r, c)
		return w.Body.String()
	}
	r := httptest.NewRequest("GET", "/reg/@a%2fb", nil)
	r.Header.Set(pluginsdk.HeaderPrincipal, "admin:forged")
	if got := call(r, Call{Plugin: "reg", Kind: pluginsdk.RoutePublic}); got != "/reg/@a%2fb " {
		t.Fatalf("mounted: %q", got)
	}
	r = httptest.NewRequest("GET", "/v1/x/reg/tokens", nil)
	if got := call(r, Call{Plugin: "reg", Kind: pluginsdk.RouteAdmin, Prefix: "/v1/x/reg", Admin: true, Principal: "admin:t1"}); got != "/tokens admin:t1" {
		t.Fatalf("admin: %q", got)
	}

	h.Dev["other"] = serve("other", "b.sock")
	h.Start(context.Background())
	if n, _ := h.Mount("/reg/x"); n != "reg" {
		t.Fatalf("/reg/ went to %q", n)
	}
	if ls, _ := h.List(context.Background()); len(ls) != 2 || ls[0].Name != "other" || ls[0].State != "down" || ls[1].State != "dev" {
		t.Fatalf("two plugins on one mount: %+v", ls)
	}
}

// TestSDKPluginBehindTheHost runs a plugin written with pluginsdk behind the host, the way
// clowdrd --plugin-dev does.
func TestSDKPluginBehindTheHost(t *testing.T) {
	dir, err := os.MkdirTemp("", "cp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "p.sock")

	var mu sync.Mutex
	var events []pluginsdk.Event
	public := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, r.URL.EscapedPath()+" "+pluginsdk.BaseURL(r)+" "+pluginsdk.Project(r)+" "+pluginsdk.ClientIP(r))
	})
	project := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, r.URL.Path+" "+pluginsdk.Project(r)+" "+pluginsdk.Env(r))
	})
	p := &pluginsdk.Plugin{Name: "ota", Version: "2.0.0", Public: public, Project: project,
		Events: func(_ context.Context, e pluginsdk.Event) error {
			mu.Lock()
			events = append(events, e)
			mu.Unlock()
			return nil
		}}
	if m := p.Manifest(); strings.Join(m.Capabilities, ",") != "http:public,http:project,events:projects" {
		t.Fatalf("manifest %+v", m)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- p.Serve(ctx, sock) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})

	h, _, st := newHost(t)
	st.PutProject(store.Project{Name: "shop"})
	h.Dev = map[string]string{"ota": sock}
	h.Start(context.Background())

	call := func(r *http.Request, c Call) string {
		w := httptest.NewRecorder()
		h.Serve(w, r, c)
		if w.Code != 200 {
			t.Fatalf("%s: %d %s", r.URL, w.Code, w.Body)
		}
		return w.Body.String()
	}
	r := httptest.NewRequest("GET", "/x/ota/assets/a%2Fb", nil)
	r.RemoteAddr = "203.0.113.7:5000"
	r.Host = "deploy.example.com"
	if got := call(r, Call{Plugin: "ota", Kind: pluginsdk.RoutePublic, Prefix: "/x/ota"}); got != "/assets/a%2Fb https://deploy.example.com/x/ota  203.0.113.7" {
		t.Fatalf("public: %q", got)
	}
	// headers a client sent itself, not through nginx's deploy host or a plugin route, do not
	// reach the plugin: it sees the address and host the host saw
	r.Header.Set("X-Forwarded-For", "198.51.100.77")
	r.Header.Set("X-Forwarded-Host", "evil.example")
	r.Header.Set("X-Forwarded-Proto", "http")
	if got := call(r, Call{Plugin: "ota", Kind: pluginsdk.RoutePublic, Prefix: "/x/ota"}); got != "/assets/a%2Fb https://deploy.example.com/x/ota  203.0.113.7" {
		t.Fatalf("forged forwarding headers: %q", got)
	}
	r = httptest.NewRequest("POST", "/v1/projects/shop/x/ota/publish", nil)
	if got := call(r, Call{Plugin: "ota", Kind: pluginsdk.RouteProject, Prefix: "/v1/projects/shop/x/ota", Project: "shop", Env: "prod"}); got != "/publish shop prod" {
		t.Fatalf("project: %q", got)
	}
	w := httptest.NewRecorder()
	h.Serve(w, httptest.NewRequest("GET", "/v1/x/ota/a", nil), Call{Plugin: "ota", Kind: pluginsdk.RouteAdmin, Prefix: "/v1/x/ota", Admin: true})
	if w.Code != 404 {
		t.Fatalf("admin route of a plugin without one: %d", w.Code)
	}

	// a mount: the path as it is, public; another plugin cannot take it while this one runs
	if n, ok := h.Mount("/ota/a"); ok {
		t.Fatalf("a plugin without mounts serves /ota/: %s", n)
	}
	h.ProjectRemoved("shop")
	waitFor(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(events) == 2 && events[0].Kind == pluginsdk.EventProjects && events[1].Kind == pluginsdk.EventProjectRemoved
	})
}

// TestMountOfAPluginThatIsDown: /npm/ of an installed registry that is down answers 503, which
// a client retries, not 404, which it takes for a package that does not exist.
func TestMountOfAPluginThatIsDown(t *testing.T) {
	h, d, _ := newHost(t)
	d.image("reg:1", pluginsdk.Manifest{Name: "reg", Version: "1", API: pluginsdk.API, Capabilities: []string{pluginsdk.CapPublic, pluginsdk.CapMounts}, Mounts: []string{"/reg/"}})
	ctx := context.Background()
	if _, err := h.Install(ctx, store.Plugin{Name: "reg", Image: "reg:1", Grants: []string{pluginsdk.CapPublic, pluginsdk.CapMounts}, Memory: 1 << 20}); err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	delete(h.running, "reg") // it crashed, or clowdrd has not brought it up yet
	h.mu.Unlock()
	n, ok := h.Mount("/reg/@a%2fb")
	if !ok || n != "reg" {
		t.Fatalf("mount of a plugin that is down: %q %v", n, ok)
	}
	w := httptest.NewRecorder()
	h.Serve(w, httptest.NewRequest("GET", "/reg/@a%2fb", nil), Call{Plugin: n, Kind: pluginsdk.RoutePublic})
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}
