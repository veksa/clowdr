package plugin

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/veksa/clowdr/internal/deploy/fake"
	"github.com/veksa/clowdr/internal/runtime"
	"github.com/veksa/clowdr/internal/store"

	"github.com/veksa/clowdr/pluginsdk"
)

// fakePlugin is what an image runs: a manifest, and a record of what reached it.
type fakePlugin struct {
	manifest pluginsdk.Manifest
	problems []pluginsdk.Problem // its answer to pluginsdk.PathStatus
	mu       sync.Mutex
	requests []*http.Request
	events   []pluginsdk.Event
}

func (p *fakePlugin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/_clowdr/manifest":
		json.NewEncoder(w).Encode(p.manifest)
	case pluginsdk.PathStatus:
		p.mu.Lock()
		json.NewEncoder(w).Encode(pluginsdk.Report{Problems: p.problems})
		p.mu.Unlock()
	case "/_clowdr/events":
		var e pluginsdk.Event
		json.NewDecoder(r.Body).Decode(&e)
		p.mu.Lock()
		p.events = append(p.events, e)
		p.mu.Unlock()
	default:
		p.mu.Lock()
		p.requests = append(p.requests, r.Clone(context.Background()))
		p.mu.Unlock()
		io.WriteString(w, "plugin saw "+r.URL.Path)
	}
}

func (p *fakePlugin) last() *http.Request {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.requests[len(p.requests)-1]
}

func (p *fakePlugin) eventKinds() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for _, e := range p.events {
		out = append(out, e.Kind)
	}
	return out
}

// docker starts the fake plugin of an image on the socket folder mounted into its container.
type docker struct {
	*fake.Docker
	images  map[string]*fakePlugin
	servers []*http.Server
}

func (d *docker) ContainerStart(ctx context.Context, id string) error {
	if err := d.Docker.ContainerStart(ctx, id); err != nil {
		return err
	}
	c := d.ByName[id]
	p := d.images[c.Config.Image]
	if p == nil {
		return nil // an image that never serves
	}
	var dir string
	for _, m := range c.Config.Mounts {
		if m.Target == sockInside {
			dir = m.Source
		}
	}
	l, err := net.Listen("unix", filepath.Join(dir, socketName))
	if err != nil {
		return err
	}
	s := &http.Server{Handler: p}
	d.servers = append(d.servers, s)
	go s.Serve(l)
	return nil
}

func (d *docker) ContainerStop(ctx context.Context, id string, grace time.Duration) error {
	for _, s := range d.servers {
		s.Close()
	}
	d.servers = nil
	return d.Docker.ContainerStop(ctx, id, grace)
}

func newHost(t *testing.T) (*Host, *docker, *store.Store) {
	t.Helper()
	// Unix socket paths are short (104 bytes on macOS): no t.TempDir.
	run, err := os.MkdirTemp("", "cp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(run) })
	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	d := &docker{Docker: fake.NewDocker(), images: map[string]*fakePlugin{}}
	t.Cleanup(func() { d.ContainerStop(context.Background(), "", 0) })
	h := &Host{Docker: d, Store: st, RunDir: run, Wait: time.Second, Limits: func() Limits { return Limits{Pids: 100, CPUs: 0.5} }}
	return h, d, st
}

func (d *docker) image(ref string, m pluginsdk.Manifest) *fakePlugin {
	p := &fakePlugin{manifest: m}
	d.images[ref] = p
	d.AddImage(ref)
	return p
}

var otaManifest = pluginsdk.Manifest{Name: "ota", Version: "1.0.0", API: pluginsdk.API, Capabilities: []string{pluginsdk.CapPublic, pluginsdk.CapProject, pluginsdk.CapProjects}}

func TestInstallRunsTheImageLockedDown(t *testing.T) {
	h, d, st := newHost(t)
	d.image("ghcr.io/acme/ota:1", otaManifest)
	st.PutProject(store.Project{Name: "shop"})
	m, err := h.Install(context.Background(), store.Plugin{Name: "ota", Image: "ghcr.io/acme/ota:1", Grants: []string{pluginsdk.CapPublic, pluginsdk.CapProject, pluginsdk.CapProjects}, Memory: 32 << 20, Env: map[string]string{"B": "2", "A": "1"}})
	if err != nil {
		t.Fatal(err)
	}
	if m.Version != "1.0.0" {
		t.Fatalf("manifest %+v", m)
	}
	c := d.ByName[containerName("ota")].Config
	if c.Log == nil || c.Log.Config["max-size"] == "" {
		t.Fatalf("the plugin's log is not rotated: %+v", c.Log)
	}
	if c.Network != "none" || !c.ReadOnly || !c.Hardened || !c.DropAllCaps || c.Memory != 32<<20 || c.Pids != 100 || c.NanoCPUs != 5e8 {
		t.Fatalf("container not locked down: %+v", c)
	}
	if c.Labels[runtime.LabelMemory] != "33554432" || c.Labels[runtime.LabelRole] != runtime.RolePlugin {
		t.Fatalf("labels %v", c.Labels)
	}
	if len(c.Mounts) < 2 || !c.Mounts[0].ReadOnly || c.Mounts[0].Target != "/run/clowdr" || c.Mounts[1].ReadOnly || c.Mounts[1].Target != "/run/clowdr/sock" {
		t.Fatalf("the plugin may write to more than its socket folder: %+v", c.Mounts)
	}
	if strings.Join(c.Env, " ") != "CLOWDR_PLUGIN=ota CLOWDR_SOCKET=/run/clowdr/sock/plugin.sock CLOWDR_HOST=/run/clowdr/host.sock CLOWDR_DATA=/data GOMEMLIMIT=28521267B A=1 B=2" {
		t.Fatalf("env %v", c.Env)
	}
	p, err := st.Plugin("ota")
	if err != nil || p.Version != "1.0.0" || p.ImageID != "ghcr.io/acme/ota:1" {
		t.Fatalf("stored %+v %v", p, err)
	}
	waitFor(t, func() bool {
		return strings.Join(d.images["ghcr.io/acme/ota:1"].eventKinds(), ",") == pluginsdk.EventProjects
	})
}

func TestEgressGrantGivesANetwork(t *testing.T) {
	h, d, _ := newHost(t)
	d.image("mail:1", pluginsdk.Manifest{Name: "mail", Version: "1", API: pluginsdk.API, Capabilities: []string{pluginsdk.CapEgress}})
	if _, err := h.Install(context.Background(), store.Plugin{Name: "mail", Image: "mail:1", Grants: []string{pluginsdk.CapEgress}, Memory: 16 << 20}); err != nil {
		t.Fatal(err)
	}
	if n := d.ByName[containerName("mail")].Config.Network; n != "bridge" {
		t.Fatalf("network %q", n)
	}
}

func TestInstallRefusesWhatWasNotGranted(t *testing.T) {
	h, d, st := newHost(t)
	d.image("ota:1", otaManifest)
	_, err := h.Install(context.Background(), store.Plugin{Name: "ota", Image: "ota:1", Grants: []string{pluginsdk.CapPublic}, Memory: 1 << 20})
	if err == nil || !strings.Contains(err.Error(), "http:project, events:projects, which were not granted") {
		t.Fatalf("err %v", err)
	}
	if _, ok := d.ByName[containerName("ota")]; ok {
		t.Fatal("refused plugin left running")
	}
	if _, err := st.Plugin("ota"); err == nil {
		t.Fatal("refused plugin saved")
	}
}

func TestInstallRefusesAnotherName(t *testing.T) {
	h, d, _ := newHost(t)
	d.image("ota:1", otaManifest)
	_, err := h.Install(context.Background(), store.Plugin{Name: "updates", Image: "ota:1", Grants: pluginsdk.Capabilities, Memory: 1 << 20})
	if err == nil || !strings.Contains(err.Error(), `the image is plugin "ota", not "updates"`) {
		t.Fatalf("err %v", err)
	}
}

func TestFailedUpgradeStartsThePreviousVersion(t *testing.T) {
	h, d, st := newHost(t)
	d.image("ota:1", otaManifest)
	d.AddImage("ota:broken") // never serves
	ctx := context.Background()
	if _, err := h.Install(ctx, store.Plugin{Name: "ota", Image: "ota:1", Grants: otaManifest.Capabilities, Memory: 1 << 20}); err != nil {
		t.Fatal(err)
	}
	h.Wait = 300 * time.Millisecond
	if _, err := h.Install(ctx, store.Plugin{Name: "ota", Image: "ota:broken", Grants: otaManifest.Capabilities, Memory: 1 << 20}); err == nil || !strings.Contains(err.Error(), "did not answer") {
		t.Fatalf("err %v", err)
	}
	if img := d.ByName[containerName("ota")].Config.Image; img != "ota:1" {
		t.Fatalf("running %s", img)
	}
	if p, _ := st.Plugin("ota"); p.Image != "ota:1" {
		t.Fatalf("stored %+v", p)
	}
	if h.instance("ota") == nil {
		t.Fatal("previous version not connected")
	}
}

func TestServePassesOnlyItsRoutes(t *testing.T) {
	h, d, _ := newHost(t)
	p := d.image("ota:1", pluginsdk.Manifest{Name: "ota", Version: "1", API: pluginsdk.API, Capabilities: []string{pluginsdk.CapPublic, pluginsdk.CapProject}})
	if _, err := h.Install(context.Background(), store.Plugin{Name: "ota", Image: "ota:1", Grants: pluginsdk.Capabilities, Memory: 1 << 20}); err != nil {
		t.Fatal(err)
	}

	r := httptest.NewRequest("GET", "https://deploy.example.com/x/ota/manifest%2Fa?x=1", nil)
	r.Header.Set("X-Clowdr-Project", "forged")
	r.Header.Set("Authorization", "Bearer public-may-keep-it")
	w := httptest.NewRecorder()
	h.Serve(w, r, Call{Plugin: "ota", Kind: pluginsdk.RoutePublic, Prefix: "/x/ota"})
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	got := p.last()
	if got.URL.RawPath != "/public/manifest%2Fa" && got.URL.EscapedPath() != "/public/manifest%2Fa" {
		t.Fatalf("path %q", got.URL.EscapedPath())
	}
	if got.URL.RawQuery != "x=1" || got.Header.Get(pluginsdk.HeaderProject) != "" || got.Header.Get(pluginsdk.HeaderRoute) != pluginsdk.RoutePublic || got.Header.Get(pluginsdk.HeaderPrefix) != "/x/ota" {
		t.Fatalf("request %v %v", got.URL, got.Header)
	}
	if got.Header.Get("Authorization") != "Bearer public-may-keep-it" {
		t.Fatalf("a public route's own authorization: %q", got.Header.Get("Authorization"))
	}
	// a clowdr token, a client address under another name: never passed to a public route
	for _, auth := range []string{"Bearer clw_ab_cd", "Basic " + base64.StdEncoding.EncodeToString([]byte("x:clw_ab_cd"))} {
		r = httptest.NewRequest("GET", "https://deploy.example.com/x/ota/a", nil)
		r.Header.Set("Authorization", auth)
		r.Header.Set("X-Real-IP", "10.0.0.1")
		r.Header.Set("Forwarded", "for=10.0.0.1")
		h.Serve(httptest.NewRecorder(), r, Call{Plugin: "ota", Kind: pluginsdk.RoutePublic, Prefix: "/x/ota"})
		got = p.last()
		if got.Header.Get("Authorization") != "" || got.Header.Get("X-Real-Ip") != "" || got.Header.Get("Forwarded") != "" {
			t.Fatalf("passed %v", got.Header)
		}
	}

	r = httptest.NewRequest("POST", "https://deploy.example.com/v1/projects/shop/x/ota/updates", strings.NewReader("{}"))
	r.Header.Set("Authorization", "Bearer clw_secret")
	w = httptest.NewRecorder()
	h.Serve(w, r, Call{Plugin: "ota", Kind: pluginsdk.RouteProject, Prefix: "/v1/projects/shop/x/ota", Project: "shop", Env: "prod"})
	got = p.last()
	if w.Code != 200 || got.URL.Path != "/projects/shop/updates" || got.Header.Get("Authorization") != "" || got.Header.Get(pluginsdk.HeaderProject) != "shop" || got.Header.Get(pluginsdk.HeaderEnv) != "prod" {
		t.Fatalf("%d %v %v", w.Code, got.URL, got.Header)
	}

	w = httptest.NewRecorder()
	h.Serve(w, httptest.NewRequest("GET", "/v1/x/ota/all", nil), Call{Plugin: "ota", Kind: pluginsdk.RouteAdmin, Prefix: "/v1/x/ota", Admin: true})
	if w.Code != 404 {
		t.Fatalf("admin route of a plugin without it: %d", w.Code)
	}
	w = httptest.NewRecorder()
	h.Serve(w, httptest.NewRequest("GET", "/x/none/a", nil), Call{Plugin: "none", Kind: pluginsdk.RoutePublic, Prefix: "/x/none"})
	if w.Code != 404 {
		t.Fatalf("unknown plugin: %d", w.Code)
	}
}

func TestProjectEventsReachOnlyPluginsThatAskedForThem(t *testing.T) {
	h, d, _ := newHost(t)
	withEvents := d.image("ota:1", otaManifest)
	without := d.image("web:1", pluginsdk.Manifest{Name: "web", Version: "1", API: pluginsdk.API, Capabilities: []string{pluginsdk.CapPublic}})
	ctx := context.Background()
	h.Install(ctx, store.Plugin{Name: "ota", Image: "ota:1", Grants: pluginsdk.Capabilities, Memory: 1 << 20})
	h.Install(ctx, store.Plugin{Name: "web", Image: "web:1", Grants: pluginsdk.Capabilities, Memory: 1 << 20})
	h.ProjectRenamed("shop", "store")
	h.ProjectRemoved("store")
	waitFor(t, func() bool { return len(withEvents.eventKinds()) == 3 })
	if k := without.eventKinds(); len(k) != 0 {
		t.Fatalf("plugin without events:projects got %v", k)
	}
}

// TestProjectEventsKeepTheirOrder: renames that follow each other reach a plugin in the order
// they were made, or a plugin would move a project's data to a name it no longer has.
func TestProjectEventsKeepTheirOrder(t *testing.T) {
	h, d, _ := newHost(t)
	ota := d.image("ota:1", otaManifest)
	h.Install(context.Background(), store.Plugin{Name: "ota", Image: "ota:1", Grants: pluginsdk.Capabilities, Memory: 1 << 20})
	n0 := len(ota.eventKinds()) // the projects it was told about at start
	const n = 30
	for i := range n {
		h.ProjectRenamed(fmt.Sprint("p", i), fmt.Sprint("p", i+1))
	}
	waitFor(t, func() bool { return len(ota.eventKinds()) == n0+n })
	ota.mu.Lock()
	defer ota.mu.Unlock()
	for i, e := range ota.events[n0:] {
		if e.Project != fmt.Sprint("p", i) || e.To != fmt.Sprint("p", i+1) {
			t.Fatalf("event %d: %s → %s", i, e.Project, e.To)
		}
	}
}

func TestStartBringsInstalledPluginsBack(t *testing.T) {
	h, d, st := newHost(t)
	d.image("ota:1", otaManifest)
	if _, err := h.Install(context.Background(), store.Plugin{Name: "ota", Image: "ota:1", Grants: pluginsdk.Capabilities, Memory: 1 << 20}); err != nil {
		t.Fatal(err)
	}
	// clowdrd restarts; the container was stopped meanwhile.
	d.ContainerStop(context.Background(), containerName("ota"), 0)
	h2 := &Host{Docker: d, Store: st, RunDir: h.RunDir, Wait: time.Second}
	h2.Start(context.Background())
	ls, err := h2.List(context.Background())
	if err != nil || len(ls) != 1 || ls[0].State != "running" || ls[0].Version != "1.0.0" {
		t.Fatalf("%+v %v", ls, err)
	}
	if err := h2.Uninstall(context.Background(), "ota", true); err != nil {
		t.Fatal(err)
	}
	if _, ok := d.Vols[VolumeName("ota")]; ok {
		t.Fatal("purge kept the volume")
	}
	if ls, _ := h2.List(context.Background()); len(ls) != 0 {
		t.Fatalf("after uninstall %+v", ls)
	}
}

func TestManifestCheck(t *testing.T) {
	for _, c := range []struct {
		m    pluginsdk.Manifest
		want string
	}{
		{pluginsdk.Manifest{Name: "ota", Version: "1", API: 2}, "protocol 2"},
		{pluginsdk.Manifest{Name: "ota", API: pluginsdk.API}, "no version"},
		{pluginsdk.Manifest{Name: "ota", Version: "1", API: pluginsdk.API, Capabilities: []string{"disk:all"}}, "unknown capability"},
		{pluginsdk.Manifest{Name: "ota", Version: "1", API: pluginsdk.API, Capabilities: []string{pluginsdk.CapPublic}, Mounts: []string{"/ota/"}}, "http:mounts"},
		{pluginsdk.Manifest{Name: "ota", Version: "1", API: pluginsdk.API, Capabilities: []string{pluginsdk.CapMounts}, Mounts: []string{"/ota/"}}, "http:public"},
		{pluginsdk.Manifest{Name: "ota", Version: "1", API: pluginsdk.API, Capabilities: []string{pluginsdk.CapPublic, pluginsdk.CapMounts}, Mounts: []string{"/v1/"}}, "/v1/"},
		{pluginsdk.Manifest{Name: "ota", Version: "1", API: pluginsdk.API, Capabilities: []string{pluginsdk.CapPublic, pluginsdk.CapMounts}, Mounts: []string{"/a/b/"}}, "/a/b/"},
		{pluginsdk.Manifest{Name: "ota", Version: "1", API: pluginsdk.API, Capabilities: []string{pluginsdk.CapPublic, pluginsdk.CapMounts}, Mounts: []string{"/ota"}}, "/ota"},
	} {
		if err := checkManifest(c.m, "ota", pluginsdk.Capabilities); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v", c.m, err)
		}
	}
	if err := checkGrants([]string{"root"}); err == nil {
		t.Error("unknown grant passed")
	}
}

// waitFor waits until ok, for long enough that a loaded CI runner with -race gets there.
func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		if ok() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("timed out")
}
