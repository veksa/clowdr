package pluginsdk

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHandlerKeepsRoutesApart(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(r.URL.Path)) })
	p := &Plugin{Name: "x", Version: "1", Public: ok, Admin: ok,
		Events: func(context.Context, Event) error { return errors.New("busy") }}
	h := p.Handler()
	do := func(method, path, route, project string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(`{"kind":"projects"}`))
		if route != "" {
			r.Header.Set(HeaderRoute, route)
		}
		if project != "" {
			r.Header.Set(HeaderProject, project)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if w := do("GET", "/public", RoutePublic, ""); w.Code != 200 || w.Body.String() != "/" {
		t.Fatalf("public root: %d %q", w.Code, w.Body)
	}
	if w := do("GET", "/publicity", RoutePublic, ""); w.Code != 404 {
		t.Fatalf("a path that only starts like /public: %d", w.Code)
	}
	// A request whose route header says otherwise never reaches the handler of its path.
	if w := do("GET", "/admin/x", RoutePublic, ""); w.Code != 404 {
		t.Fatalf("admin path on a public route: %d", w.Code)
	}
	if w := do("GET", "/projects/shop/x", RouteProject, "shop"); w.Code != 404 {
		t.Fatalf("project route of a plugin without one: %d", w.Code)
	}
	if w := do("POST", PathEvents, "", ""); w.Code != 500 {
		t.Fatalf("failed event: %d", w.Code)
	}
	if w := do("GET", PathManifest, "", ""); !strings.Contains(w.Body.String(), `"capabilities":["http:public","http:admin","events:projects"]`) {
		t.Fatalf("manifest %s", w.Body)
	}
}

func TestServeNeedsANameAndASocket(t *testing.T) {
	t.Setenv(EnvSocket, "")
	if err := (&Plugin{Name: "x", Version: "1"}).ListenAndServe(context.Background()); err == nil {
		t.Fatal("served without a socket")
	}
	if err := (&Plugin{}).Serve(context.Background(), "/nonexistent/p.sock"); err == nil {
		t.Fatal("served without a name")
	}
	t.Setenv(EnvData, "")
	if DataDir() != "/data" {
		t.Fatal(DataDir())
	}
}
