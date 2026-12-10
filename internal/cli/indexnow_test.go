package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/veksa/clowdr/internal/indexnow"
)

// noNetwork keeps tests off the real IndexNow API.
type noNetwork struct{}

func (noNetwork) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("no network in tests")
}

const indexNowKey = "0123456789abcdef"

const indexNowDeploy = shopDeploy + `    indexnow: { key: ` + indexNowKey + ` }
`

// fakeIndexNow serves shop.example.com (key file and sitemap) and the IndexNow endpoint, and
// records the URLs submitted.
type fakeIndexNow struct {
	mu     sync.Mutex
	posts  [][]string
	status int
}

func (f *fakeIndexNow) submitted() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.posts
}

func (f *fakeIndexNow) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Host == "indexnow.example.test":
		var body struct {
			URLList []string `json:"urlList"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.posts = append(f.posts, body.URLList)
		f.mu.Unlock()
		w.WriteHeader(f.status)
	case r.Host == "shop.example.com" && r.URL.Path == "/"+indexNowKey+".txt":
		w.Write([]byte(indexNowKey))
	case r.Host == "shop.example.com" && r.URL.Path == "/sitemap.xml":
		w.Write([]byte(`<urlset><url><loc>https://shop.example.com/</loc></url><url><loc>https://shop.example.com/shoes</loc></url><url><loc>https://shop.example.com/hats</loc></url></urlset>`))
	default:
		http.NotFound(w, r)
	}
}

// toServer sends every https request to one test server, keeping its host.
type toServer struct{ addr string }

func (t toServer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Host = r.URL.Host
	r.URL.Scheme, r.URL.Host = "http", t.addr
	return http.DefaultTransport.RoundTrip(r)
}

func indexNowHarness(t *testing.T) (*harness, *fakeIndexNow) {
	h := newHarness(t)
	f := &fakeIndexNow{status: http.StatusAccepted}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	h.indexNow = &indexnow.Notifier{Endpoint: "https://indexnow.example.test/indexnow", HTTP: &http.Client{Transport: toServer{srv.Listener.Addr().String()}}}
	if err := os.WriteFile(filepath.Join(h.dir, "deploy.yml"), []byte(indexNowDeploy), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLOWDR_TOKEN", h.srv.Project(t, "shop", "shop.example.com"))
	return h, f
}

func TestDeploySubmitsToIndexNow(t *testing.T) {
	h, f := indexNowHarness(t)
	out := h.ok("deploy")
	live := strings.Index(out, "✓ web r1 live")
	ping := strings.Index(out, "→ web: IndexNow shop.example.com, 3 URLs from /sitemap.xml\n✓ web: IndexNow accepted 3 URLs (202)")
	if live < 0 || ping < live {
		t.Fatalf("no submission after the live line:\n%s", out)
	}
	if posts := f.submitted(); len(posts) != 1 || len(posts[0]) != 3 {
		t.Fatalf("posts %v", posts)
	}

	// --no-indexnow sends nothing.
	if out := h.ok("deploy", "--no-indexnow"); strings.Contains(out, "IndexNow") {
		t.Fatalf("--no-indexnow:\n%s", out)
	}
	if n := len(f.submitted()); n != 1 {
		t.Fatalf("%d posts after --no-indexnow", n)
	}

	// A rollback submits too, unless told not to.
	contains(t, h.ok("rollback", "web"), "rolled back", "✓ web: IndexNow accepted 3 URLs")
	h.ok("rollback", "web", "--no-indexnow")
	if n := len(f.submitted()); n != 2 {
		t.Fatalf("%d posts after the rollbacks", n)
	}

	// apply does not.
	h.ok("apply")
	if n := len(f.submitted()); n != 2 {
		t.Fatalf("%d posts after apply", n)
	}
}

func TestDeployWithAFailingIndexNowStillSucceeds(t *testing.T) {
	h, f := indexNowHarness(t)
	f.status = http.StatusTooManyRequests
	out := h.ok("deploy")
	contains(t, out, "✓ web r1 live", "! web: IndexNow failed after 0 of 3 URLs", "429")
	if strings.Contains(out, "IndexNow accepted") {
		t.Fatalf("a failed submission reported as accepted:\n%s", out)
	}
	// clowctl indexnow is the retry; it exits with 1 while IndexNow refuses.
	_, errOut, err := h.run("indexnow")
	if code, ok := err.(exitError); !ok || code != 1 {
		t.Fatalf("indexnow with a failing endpoint: %v\n%s", err, errOut)
	}
	f.status = http.StatusOK
	contains(t, h.ok("indexnow"), "✓ web: IndexNow accepted 3 URLs (200)")
}

func TestFailedDeploySubmitsNothing(t *testing.T) {
	h, f := indexNowHarness(t)
	h.srv.Prober.SetSick("example/web:1")
	out := h.fails("deploy")
	if strings.Contains(out, "IndexNow") || len(f.submitted()) != 0 {
		t.Fatalf("a failed deploy submitted to IndexNow: %s %v", out, f.submitted())
	}
}

func TestIndexNowCommand(t *testing.T) {
	h, f := indexNowHarness(t)
	contains(t, h.ok("indexnow", "web", "/a", "/b"), "→ web: IndexNow shop.example.com, 2 URLs\n", "accepted 2 URLs")
	if posts := f.submitted(); len(posts) != 1 || strings.Join(posts[0], " ") != "https://shop.example.com/a https://shop.example.com/b" {
		t.Fatalf("posts %v", posts)
	}
	// Without a service the only one with an indexnow block is used.
	contains(t, h.ok("indexnow", "/c"), "1 URLs")
	contains(t, h.fails("indexnow", "web", "a b"), "not a URL path")
	contains(t, h.fails("indexnow", "api"), "not in deploy.yml")

	os.WriteFile(filepath.Join(h.dir, "deploy.yml"), []byte(shopDeploy), 0o644)
	contains(t, h.fails("indexnow"), "no service in deploy.yml has an indexnow block")
	contains(t, h.fails("indexnow", "web"), "no indexnow block for env prod")
	if n := len(f.submitted()); n != 2 {
		t.Fatalf("%d posts", n)
	}
}

// A server that lists the indexnow feature gets the key in the spec and serves the key file; an
// older one would refuse the field, so it gets a spec without it and the user a warning.
func TestIndexNowKeyOnlyGoesToServersThatServeIt(t *testing.T) {
	h, _ := indexNowHarness(t)
	out := h.ok("deploy")
	if strings.Contains(out, "must serve") {
		t.Fatalf("warned against a server that serves the key:\n%s", out)
	}
	if v, err := h.srv.Store.Service("shop", "web"); err != nil || v.Spec.IndexNowKey != indexNowKey {
		t.Fatalf("key on the server: %+v %v", v, err)
	}
	contains(t, h.ok("diff"), "web: unchanged")

	// An older clowdrd: no indexnow feature, and a spec with the field is refused.
	api := h.srv.API.Handler()
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/version" {
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"version":"0.8.0","features":["allow-outdated","migrate"]}`))
			return
		}
		body, _ := io.ReadAll(r.Body)
		if bytes.Contains(body, []byte("indexnow_key")) {
			http.Error(w, `{"error":"bad request: json: unknown field \"indexnow_key\""}`, http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		api.ServeHTTP(w, r)
	}))
	t.Cleanup(old.Close)
	token := os.Getenv("CLOWDR_TOKEN")
	t.Setenv("CLOWDR_TOKEN", "")
	h.ok("context", "add", "test", old.URL, "--token", h.srv.AdminToken)
	t.Setenv("CLOWDR_TOKEN", token)

	out = h.ok("deploy")
	contains(t, out, "✓ web r2 live", "the site must serve /"+indexNowKey+".txt itself")
	if n := strings.Count(out, "must serve"); n != 1 {
		t.Fatalf("warned %d times:\n%s", n, out)
	}
	if v, _ := h.srv.Store.Service("shop", "web"); v.Spec.IndexNowKey != "" {
		t.Fatalf("the key reached an old server: %+v", v.Spec)
	}
	contains(t, h.ok("diff"), "web: unchanged")
	h.ok("apply")
}

// A server whose version cannot be read is not taken for an older one: the key stays in the
// spec, as dropping it would take the key file off a server that serves it.
func TestIndexNowKeyStaysWhenTheVersionFails(t *testing.T) {
	h, _ := indexNowHarness(t)
	h.ok("deploy")
	api := h.srv.API.Handler()
	var down atomic.Bool // after context add, which checks the server
	flaky := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/version" && down.Load() {
			http.Error(w, `{"error":"unavailable"}`, http.StatusServiceUnavailable)
			return
		}
		api.ServeHTTP(w, r)
	}))
	t.Cleanup(flaky.Close)
	token := os.Getenv("CLOWDR_TOKEN")
	t.Setenv("CLOWDR_TOKEN", "")
	h.ok("context", "add", "test", flaky.URL, "--token", h.srv.AdminToken)
	t.Setenv("CLOWDR_TOKEN", token)
	down.Store(true)

	for _, cmd := range []string{"apply", "diff"} {
		if out := h.fails(cmd); strings.Contains(out, "must serve") {
			t.Fatalf("%s took a failed version request for an old server:\n%s", cmd, out)
		}
	}
	if v, _ := h.srv.Store.Service("shop", "web"); v.Spec.IndexNowKey != indexNowKey {
		t.Fatalf("the key was taken off the server: %+v", v.Spec)
	}
}

// A rollback restores the release's own spec, and with it whether nginx serves the key file.
func TestRollbackToAReleaseWithoutTheKey(t *testing.T) {
	h, f := indexNowHarness(t)
	os.WriteFile(filepath.Join(h.dir, "deploy.yml"), []byte(shopDeploy), 0o644)
	h.ok("deploy")
	os.WriteFile(filepath.Join(h.dir, "deploy.yml"), []byte(indexNowDeploy), 0o644)
	if out := h.ok("deploy"); strings.Contains(out, "deployed without") {
		t.Fatalf("warned after a deploy:\n%s", out)
	}
	out := h.ok("rollback", "web")
	contains(t, out, "! web: IndexNow key file gone: the release rolled back to was deployed without this key, so the server does not serve /"+indexNowKey+".txt until the next deploy",
		"✓ web: IndexNow accepted 3 URLs") // this site serves the key file itself
	if v, _ := h.srv.Store.Service("shop", "web"); v.Spec.IndexNowKey != "" {
		t.Fatalf("the rollback kept the key: %+v", v.Spec)
	}
	if out := h.ok("rollback", "web", "--to", "r2"); strings.Contains(out, "deployed without") {
		t.Fatalf("warned for a release with the key:\n%s", out)
	}
	if n := len(f.submitted()); n != 3 {
		t.Fatalf("%d posts", n)
	}
}
