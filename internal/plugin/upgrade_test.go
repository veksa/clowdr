package plugin

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/veksa/clowdr/internal/store"
	"github.com/veksa/clowdr/pluginsdk"
)

// TestUpgradeKeepsWhatThePluginHas installs a plugin's new image with the grants, environment
// and memory it had, adds what --grant adds, and refuses what cannot be upgraded by itself.
func TestUpgradeKeepsWhatThePluginHas(t *testing.T) {
	h, d, st := newHost(t)
	ctx := context.Background()
	d.image("ghcr.io/acme/ota:1", otaManifest)
	if _, err := h.Install(ctx, store.Plugin{Name: "ota", Image: "ghcr.io/acme/ota:1", Grants: otaManifest.Capabilities, Memory: 24 << 20, Env: map[string]string{"A": "1"}}); err != nil {
		t.Fatal(err)
	}
	// the same tag, pulled again, is the same image
	if _, err := h.Upgrade(ctx, "ota", "", nil); !errors.Is(err, ErrUpToDate) {
		t.Fatalf("nothing new: %v", err)
	}

	// 2.0 asks for one more capability: refused until it is granted
	v2 := otaManifest
	v2.Version = "2.0.0"
	v2.Capabilities = append(slices.Clone(otaManifest.Capabilities), pluginsdk.CapEgress)
	d.image("ghcr.io/acme/ota:2", v2)
	if _, err := h.Upgrade(ctx, "ota", "ghcr.io/acme/ota:2", nil); err == nil || !strings.Contains(err.Error(), pluginsdk.CapEgress) {
		t.Fatalf("an ungranted capability: %v", err)
	}
	if p, _ := st.Plugin("ota"); p.Version != "1.0.0" {
		t.Fatalf("after a refused upgrade: %+v", p)
	}
	m, err := h.Upgrade(ctx, "ota", "ghcr.io/acme/ota:2", []string{pluginsdk.CapEgress})
	if err != nil || m.Version != "2.0.0" {
		t.Fatalf("%+v %v", m, err)
	}
	if !slices.Contains(d.Removed, "ghcr.io/acme/ota:1") {
		t.Fatalf("the image of 1.0 stays: %v", d.Removed)
	}
	p, _ := st.Plugin("ota")
	if p.Image != "ghcr.io/acme/ota:2" || p.Memory != 24<<20 || p.Env["A"] != "1" || !slices.Contains(p.Grants, pluginsdk.CapEgress) || !slices.Contains(p.Grants, pluginsdk.CapPublic) {
		t.Fatalf("kept %+v", p)
	}

	// pinned and pushed images need the new one named
	p.Image = "ghcr.io/acme/ota@sha256:abc"
	st.PutPlugin(p)
	if _, err := h.Upgrade(ctx, "ota", "", nil); err == nil || !strings.Contains(err.Error(), "--image") {
		t.Fatalf("a digest: %v", err)
	}
	p.Image = "clowdr.local/plugin/ota:i-123"
	st.PutPlugin(p)
	if _, err := h.Upgrade(ctx, "ota", "", nil); err == nil || !strings.Contains(err.Error(), "--push") {
		t.Fatalf("a pushed image: %v", err)
	}
	if _, err := h.Upgrade(ctx, "nope", "", nil); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("not installed: %v", err)
	}
}

// TestUpgradeOfAnOfficialPlugin tries again the move to clowdrd's version, and only that.
func TestUpgradeOfAnOfficialPlugin(t *testing.T) {
	h, d, st := newHost(t)
	ctx := context.Background()
	h.Version = "0.10.0"
	d.officialImage("telegram", "0.10.0", deliverManifest)
	if _, err := h.Install(ctx, h.Official(store.Plugin{Name: "telegram"})); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Upgrade(ctx, "telegram", "", nil); !errors.Is(err, ErrUpToDate) {
		t.Fatalf("on clowdrd's version: %v", err)
	}
	if _, err := h.Upgrade(ctx, "telegram", "ghcr.io/acme/tg:1", nil); err == nil || !strings.Contains(err.Error(), "official") {
		t.Fatalf("another image: %v", err)
	}
	h.Version = "0.11.0" // its move failed at start
	d.officialImage("telegram", "0.11.0", deliverManifest)
	if _, err := h.Upgrade(ctx, "telegram", "", nil); err != nil {
		t.Fatal(err)
	}
	if p, _ := st.Plugin("telegram"); p.Image != officialImage("telegram", "v0.11.0") {
		t.Fatalf("not moved: %+v", p)
	}
	// an upgrade that fails goes back to the old version and drops the new image
	h.Version = "0.12.0"
	broken := deliverManifest
	broken.API = pluginsdk.API + 1
	d.officialImage("telegram", "0.12.0", broken)
	if _, err := h.Upgrade(ctx, "telegram", "", nil); err == nil {
		t.Fatal("an image of another protocol was taken")
	}
	if p, _ := st.Plugin("telegram"); p.Image != officialImage("telegram", "v0.11.0") {
		t.Fatalf("not back: %+v", p)
	}
	removed := d.Removed
	if !slices.Contains(removed, officialImage("telegram", "v0.12.0")) || slices.Contains(removed, officialImage("telegram", "v0.11.0")) {
		t.Fatalf("removed %v", removed)
	}
}

// TestHistoryOfThePlugins records installs, upgrades, failures, restarts and removals with who
// did them: the admin token of the request, or clowdrd.
func TestHistoryOfThePlugins(t *testing.T) {
	h, d, _ := newHost(t)
	admin := WithActor(context.Background(), "admin:tok1")
	d.image("ghcr.io/acme/ota:1", otaManifest)
	ota := store.Plugin{Name: "ota", Image: "ghcr.io/acme/ota:1", Grants: otaManifest.Capabilities, Memory: 24 << 20}
	if _, err := h.Install(admin, ota); err != nil {
		t.Fatal(err)
	}
	v2 := otaManifest
	v2.Version = "2.0.0"
	v2.Capabilities = append(slices.Clone(otaManifest.Capabilities), pluginsdk.CapEgress)
	d.image("ghcr.io/acme/ota:2", v2)
	h.Upgrade(admin, "ota", "ghcr.io/acme/ota:2", nil) // refused: not granted
	if _, err := h.Restart(context.Background(), "ota"); err != nil {
		t.Fatal(err)
	}
	if err := h.Uninstall(admin, "ota", true); err != nil {
		t.Fatal(err)
	}
	es, _ := h.History("ota", 10)
	var got []string
	for _, e := range es {
		line := e.Action + " " + e.From + ">" + e.To + " by " + e.By
		if e.Error != "" {
			line += " failed"
		}
		got = append(got, line)
	}
	want := []string{"remove with its data 1.0.0> by admin:tok1", "restart 1.0.0>1.0.0 by clowdrd", "upgrade 1.0.0> by admin:tok1 failed", "install >1.0.0 by admin:tok1"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("history\n%s", strings.Join(got, "\n"))
	}
}

// TestInstallOutlivesItsCaller: a client that hangs up once the old container is gone must not
// leave the plugin half installed.
func TestInstallOutlivesItsCaller(t *testing.T) {
	h, d, st := newHost(t)
	d.image("ghcr.io/acme/ota:1", otaManifest)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := h.Install(ctx, store.Plugin{Name: "ota", Image: "ghcr.io/acme/ota:1", Grants: otaManifest.Capabilities, Memory: 24 << 20}); err != nil {
		t.Fatal(err)
	}
	if p, err := st.Plugin("ota"); err != nil || p.Version != "1.0.0" || !d.ByName[containerName("ota")].Running {
		t.Fatalf("%+v %v", p, err)
	}
}

// TestAPluginGetsTheProjectEventsItMissed: a rename while the plugin is down reaches it when it
// is up again, in order, once.
func TestAPluginGetsTheProjectEventsItMissed(t *testing.T) {
	h, d, st := newHost(t)
	ota := d.image("ghcr.io/acme/ota:1", otaManifest)
	ctx := context.Background()
	if _, err := h.Install(ctx, store.Plugin{Name: "ota", Image: "ghcr.io/acme/ota:1", Grants: otaManifest.Capabilities, Memory: 24 << 20}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return len(ota.eventKinds()) == 1 }) // the list of the projects
	h.mu.Lock()
	delete(h.running, "ota") // it crashed
	h.mu.Unlock()
	h.ProjectRenamed("shop", "store")
	h.ProjectRemoved("blog")
	waitFor(t, func() bool { bs, _, _ := st.PluginEventQueue("ota"); return len(bs) == 2 })
	if _, err := h.Restart(ctx, "ota"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { bs, _, _ := st.PluginEventQueue("ota"); return len(bs) == 0 })
	var missed []string
	for _, k := range ota.eventKinds() {
		if k != pluginsdk.EventProjects {
			missed = append(missed, k)
		}
	}
	if strings.Join(missed, ",") != pluginsdk.EventProjectRenamed+","+pluginsdk.EventProjectRemoved {
		t.Fatalf("events %v", ota.eventKinds())
	}
}

// TestFailuresNobodySawAreAlerts: an official plugin that does not upgrade with clowdrd tells the
// admin, once per version; so does a declared one that does not install.
func TestFailuresNobodySawAreAlerts(t *testing.T) {
	h, d, st := newHost(t)
	var alerts []string
	h.Alert = func(_ context.Context, text string) { alerts = append(alerts, text) }
	ctx := context.Background()
	h.Version = "0.10.0"
	d.officialImage("telegram", "0.10.0", deliverManifest)
	if _, err := h.Install(ctx, h.Official(store.Plugin{Name: "telegram"})); err != nil {
		t.Fatal(err)
	}
	h.Version = "0.11.0"
	broken := deliverManifest
	broken.API = pluginsdk.API + 1
	d.officialImage("telegram", "0.11.0", broken)
	ps, _ := st.Plugins()
	h.followVersion(ctx, ps)
	h.followVersion(ctx, ps) // the hourly round does not try the same version again
	if len(alerts) != 1 || !strings.Contains(alerts[0], "plugin telegram was not upgraded to v0.11.0") {
		t.Fatalf("alerts %q", alerts)
	}
	if err := h.Ensure(ctx, store.Plugin{Name: "ota", Image: "ghcr.io/acme/none:1", Memory: 1 << 20}); err == nil {
		t.Fatal("installed from no image")
	}
	if len(alerts) != 2 || !strings.Contains(alerts[1], "plugin ota did not install as platform.yml declares it") {
		t.Fatalf("alerts %q", alerts)
	}
}
