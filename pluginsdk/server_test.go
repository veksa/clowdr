package pluginsdk

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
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

func TestListenAndServeRefusesUnknownArguments(t *testing.T) {
	args := os.Args
	defer func() { os.Args = args }()
	os.Args = []string{"plugin", "foo"}
	p := &Plugin{Name: "x", Version: "1"}
	if err := p.ListenAndServe(context.Background()); err == nil || !strings.Contains(err.Error(), "foo") {
		t.Fatalf("%v", err)
	}
	if printsManifest() {
		t.Fatal("foo is not manifest")
	}
}

// TestRunPrintsTheManifestWithoutSetup: printing the manifest opens nothing (an image build runs
// it with no data folder); a wrong argument stops before setup too.
func TestRunPrintsTheManifestWithoutSetup(t *testing.T) {
	args, stdout := os.Args, os.Stdout
	defer func() { os.Args, os.Stdout = args, stdout }()
	r, w, _ := os.Pipe()
	os.Stdout = w
	setup := func(context.Context) error { t.Error("setup ran"); return nil }
	p := &Plugin{Name: "x", Version: "1"}
	os.Args = []string{"plugin", "manifest"}
	err := p.run(setup)
	w.Close()
	out, _ := io.ReadAll(r)
	if err != nil || !strings.Contains(string(out), `"name":"x"`) {
		t.Fatalf("%v %s", err, out)
	}
	os.Args = []string{"plugin", "serve"}
	if err := p.run(setup); err == nil || !strings.Contains(err.Error(), "serve") {
		t.Fatalf("%v", err)
	}
}
