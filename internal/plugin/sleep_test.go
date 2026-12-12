package plugin

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/veksa/clowdr/internal/store"
	"github.com/veksa/clowdr/pluginsdk"
)

// TestOnDemandPluginSleepsAndWakes stops an on-demand plugin once it had no call for a while
// (not while a call is in progress), and starts it again for the next call.
func TestOnDemandPluginSleepsAndWakes(t *testing.T) {
	h, d, _ := newHost(t)
	m := pluginsdk.Manifest{Name: "reg", Version: "1", API: pluginsdk.API, Capabilities: []string{pluginsdk.CapPublic}, OnDemand: true}
	d.image("reg:1", m)
	ctx := context.Background()
	if _, err := h.Install(ctx, store.Plugin{Name: "reg", Image: "reg:1", Grants: []string{pluginsdk.CapPublic}, Memory: 1 << 20}); err != nil {
		t.Fatal(err)
	}
	in := h.instance("reg")
	state := func() string {
		ls, _ := h.List(ctx)
		return ls[0].State
	}
	h.sleepIdle(ctx)
	if state() != "running" {
		t.Fatal("a plugin that was just used went to sleep")
	}
	// a call in progress keeps it up, however long ago the last one ended
	_, done, _ := h.use(ctx, "reg")
	in.mu.Lock()
	in.used = time.Now().Add(-2 * idleAfter)
	in.mu.Unlock()
	h.sleepIdle(ctx)
	if state() != "running" {
		t.Fatal("a plugin went to sleep in the middle of a call")
	}
	done()
	in.mu.Lock()
	in.used = time.Now().Add(-2 * idleAfter)
	in.mu.Unlock()
	h.sleepIdle(ctx)
	if state() != "sleeping" || d.ByName[containerName("reg")].Running {
		t.Fatalf("an idle plugin did not sleep: %s", state())
	}
	if rs := h.Installed(); len(rs) != 1 {
		t.Fatalf("a sleeping plugin is still one the server has: %v", rs)
	}

	// a route of a kind it was not granted does not wake it
	w := httptest.NewRecorder()
	h.Serve(w, httptest.NewRequest("GET", "/v1/x/reg/a", nil), Call{Plugin: "reg", Kind: pluginsdk.RouteAdmin, Prefix: "/v1/x/reg", Admin: true})
	if w.Code != 404 || state() != "sleeping" {
		t.Fatalf("an admin route: %d, %s", w.Code, state())
	}

	w = httptest.NewRecorder()
	h.Serve(w, httptest.NewRequest("GET", "/x/reg/a", nil), Call{Plugin: "reg", Kind: pluginsdk.RoutePublic, Prefix: "/x/reg"})
	if w.Code != 200 || w.Body.String() != "plugin saw /public/a" {
		t.Fatalf("the call that wakes it: %d %s", w.Code, w.Body)
	}
	if state() != "running" {
		t.Fatalf("after the call: %s", state())
	}
}

// TestNoSleepDuringAnInstall: while an install or removal runs, the container of a name may be
// about to be another one; idle plugins wait for the next round.
func TestNoSleepDuringAnInstall(t *testing.T) {
	h, d, _ := newHost(t)
	d.image("reg:1", pluginsdk.Manifest{Name: "reg", Version: "1", API: pluginsdk.API, Capabilities: []string{pluginsdk.CapPublic}, OnDemand: true})
	ctx := context.Background()
	if _, err := h.Install(ctx, store.Plugin{Name: "reg", Image: "reg:1", Grants: []string{pluginsdk.CapPublic}, Memory: 1 << 20}); err != nil {
		t.Fatal(err)
	}
	in := h.instance("reg")
	in.mu.Lock()
	in.used = time.Now().Add(-2 * idleAfter)
	in.mu.Unlock()
	h.installing.Lock()
	h.sleepIdle(ctx)
	h.installing.Unlock()
	if h.asleep("reg") {
		t.Fatal("slept during an install")
	}
	h.sleepIdle(ctx)
	if !h.asleep("reg") {
		t.Fatal("did not sleep after it")
	}
}

// TestAPluginThatDoesNotWake: a call to a sleeping plugin whose container no longer starts is a
// 503 that says so, and the plugin stays asleep for the next call to try again.
func TestAPluginThatDoesNotWake(t *testing.T) {
	h, d, _ := newHost(t)
	d.image("reg:1", pluginsdk.Manifest{Name: "reg", Version: "1", API: pluginsdk.API, Capabilities: []string{pluginsdk.CapPublic}, OnDemand: true})
	ctx := context.Background()
	if _, err := h.Install(ctx, store.Plugin{Name: "reg", Image: "reg:1", Grants: []string{pluginsdk.CapPublic}, Memory: 1 << 20}); err != nil {
		t.Fatal(err)
	}
	in := h.instance("reg")
	in.mu.Lock()
	in.used = time.Now().Add(-2 * idleAfter)
	in.mu.Unlock()
	h.sleepIdle(ctx)
	delete(d.images, "reg:1") // its image no longer serves
	h.Wait = 100 * time.Millisecond
	w := httptest.NewRecorder()
	h.Serve(w, httptest.NewRequest("GET", "/x/reg/a", nil), Call{Plugin: "reg", Kind: pluginsdk.RoutePublic, Prefix: "/x/reg"})
	if w.Code != 503 || !strings.Contains(w.Body.String(), "did not wake") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if !h.asleep("reg") {
		t.Fatal("a plugin that did not wake is taken for awake")
	}
}

// TestStatusDoesNotWaitForAWake: while a call wakes a plugin, plugin ls answers at once.
func TestStatusDoesNotWaitForAWake(t *testing.T) {
	h, d, _ := newHost(t)
	d.image("reg:1", pluginsdk.Manifest{Name: "reg", Version: "1", API: pluginsdk.API, Capabilities: []string{pluginsdk.CapPublic}, OnDemand: true})
	ctx := context.Background()
	if _, err := h.Install(ctx, store.Plugin{Name: "reg", Image: "reg:1", Grants: []string{pluginsdk.CapPublic}, Memory: 1 << 20}); err != nil {
		t.Fatal(err)
	}
	in := h.instance("reg")
	in.mu.Lock()
	in.used = time.Now().Add(-2 * idleAfter)
	in.mu.Unlock()
	h.sleepIdle(ctx)
	delete(d.images, "reg:1") // it does not come up: the wake takes all of h.Wait
	h.Wait = 2 * time.Second
	woke := make(chan error, 1)
	go func() { _, _, err := h.use(ctx, "reg"); woke <- err }()
	waitFor(t, func() bool {
		if !in.waking.TryLock() {
			return true
		}
		in.waking.Unlock()
		return false
	})
	start := time.Now()
	ls, _ := h.List(ctx)
	if time.Since(start) > time.Second || len(ls) != 1 {
		t.Fatalf("list took %s: %+v", time.Since(start), ls)
	}
	if err := <-woke; err == nil {
		t.Fatal("woke without an image")
	}
}
