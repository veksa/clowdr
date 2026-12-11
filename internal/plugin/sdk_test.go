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
	r = httptest.NewRequest("POST", "/v1/projects/shop/x/ota/publish", nil)
	if got := call(r, Call{Plugin: "ota", Kind: pluginsdk.RouteProject, Prefix: "/v1/projects/shop/x/ota", Project: "shop", Env: "prod"}); got != "/publish shop prod" {
		t.Fatalf("project: %q", got)
	}
	w := httptest.NewRecorder()
	h.Serve(w, httptest.NewRequest("GET", "/v1/x/ota/a", nil), Call{Plugin: "ota", Kind: pluginsdk.RouteAdmin, Prefix: "/v1/x/ota", Admin: true})
	if w.Code != 404 {
		t.Fatalf("admin route of a plugin without one: %d", w.Code)
	}
	h.ProjectRemoved("shop")
	waitFor(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(events) == 2 && events[0].Kind == pluginsdk.EventProjects && events[1].Kind == pluginsdk.EventProjectRemoved
	})
}
