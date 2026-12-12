package plugin

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/veksa/clowdr/internal/runtime"
	"github.com/veksa/clowdr/internal/store"
	"github.com/veksa/clowdr/pluginsdk"
)

var deliverManifest = pluginsdk.Manifest{Name: "telegram", Version: "1", API: pluginsdk.API, Memory: 16 << 20,
	Capabilities: []string{pluginsdk.CapNotifyDeliver, pluginsdk.CapEgress}}

// officialImage makes the image of official plugin name at version, with its manifest label.
func (d *docker) officialImage(name, version string, m pluginsdk.Manifest) *fakePlugin {
	ref := OfficialImage(name, version)
	b, _ := json.Marshal(m)
	d.ImageLabels[ref] = map[string]string{pluginsdk.LabelManifest: string(b)}
	return d.image(ref, m)
}

func TestOfficialImage(t *testing.T) {
	for v, want := range map[string]string{"0.10.0": "ghcr.io/veksa/clowdr-telegram:v0.10.0", "0.10.0-rc.1": "ghcr.io/veksa/clowdr-telegram:v0.10.0-rc.1", "stand-dev": "ghcr.io/veksa/clowdr-telegram:stand-dev"} {
		if got := OfficialImage("telegram", v); got != want {
			t.Errorf("%s: %s", v, got)
		}
	}
}

func notifications(p *fakePlugin) []pluginsdk.Notification {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []pluginsdk.Notification
	for _, e := range p.events {
		if e.Kind == pluginsdk.EventNotify {
			out = append(out, *e.Notify)
		}
	}
	return out
}

func TestNotificationsReachTheDeliverers(t *testing.T) {
	h, d, _ := newHost(t)
	h.Version = "0.10.0"
	tg := d.officialImage("telegram", "0.10.0", deliverManifest)
	reports := d.image("reports:1", pluginsdk.Manifest{Name: "reports", Version: "1", API: pluginsdk.API, Capabilities: []string{pluginsdk.CapNotifySend}})
	ota := d.image("ota:1", otaManifest)
	ctx := context.Background()
	if _, err := h.Install(ctx, h.Official(store.Plugin{Name: "telegram"})); err != nil {
		t.Fatal(err)
	}
	for _, p := range []store.Plugin{
		{Name: "reports", Image: "reports:1", Grants: []string{pluginsdk.CapNotifySend}, Memory: 1 << 20},
		{Name: "ota", Image: "ota:1", Grants: pluginsdk.Capabilities, Memory: 1 << 20},
	} {
		if _, err := h.Install(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	if got := strings.Join(h.Deliverers(), ","); got != "telegram" {
		t.Fatal(got)
	}

	// the server's alert
	h.Notify(pluginsdk.Notification{Project: "shop", Service: "api", Source: pluginsdk.SourceServer, Kind: "crash", Severity: "error", Text: "exited with 1"})
	// a plugin's report, through its host API; Source is set by the host, not by the caller
	host := func(name string) *pluginsdk.Host {
		return &pluginsdk.Host{Socket: filepath.Join(h.RunDir, name, hostSocketName)}
	}
	if err := host("reports").Notify(ctx, pluginsdk.Notification{Project: "shop", Source: "clowdrd", Kind: "digest", Title: "Daily", Text: "12 signups"}); err != nil {
		t.Fatal(err)
	}
	// a plugin without notify:send may not
	if err := host("ota").Notify(ctx, pluginsdk.Notification{Text: "x"}); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("ota sent a notification: %v", err)
	}
	waitFor(t, func() bool { return len(notifications(tg)) == 2 })
	byKind := map[string]pluginsdk.Notification{}
	for _, n := range notifications(tg) {
		byKind[n.Kind] = n
	}
	if n := byKind["crash"]; n.Source != "clowdrd" || n.Text != "exited with 1" {
		t.Fatalf("%+v", n)
	}
	if n := byKind["digest"]; n.Source != "reports" || n.Severity != "info" || n.Time.IsZero() {
		t.Fatalf("%+v", n)
	}
	time.Sleep(50 * time.Millisecond)
	if len(notifications(reports))+len(notifications(ota)) != 0 {
		t.Fatal("a plugin that does not deliver got a notification")
	}
}

func TestOfficialPluginsComeWithWhatTheyAskFor(t *testing.T) {
	h, d, st := newHost(t)
	h.Version = "0.10.0"
	d.officialImage("telegram", "0.10.0", deliverManifest)
	ctx := context.Background()
	env := map[string]string{"TELEGRAM_TOKEN": "t", "TELEGRAM_CHAT_ID": "1"}
	if err := h.Ensure(ctx, store.Plugin{Name: "telegram", Env: env}); err != nil {
		t.Fatal(err)
	}
	p, err := st.Plugin("telegram")
	if err != nil || !p.Official || p.Memory != 16<<20 || strings.Join(p.Grants, ",") != "notify:deliver,net:egress" {
		t.Fatalf("%+v %v", p, err)
	}
	installed := p.Updated
	if err := h.Ensure(ctx, store.Plugin{Name: "telegram", Env: env}); err != nil {
		t.Fatal(err)
	}
	if p, _ := st.Plugin("telegram"); !p.Updated.Equal(installed) {
		t.Fatal("declaring it again reinstalled it")
	}

	// clowdrd 0.11.0 starts: the plugin moves to its image
	d.officialImage("telegram", "0.11.0", deliverManifest)
	h2 := &Host{Docker: d, Store: st, RunDir: h.RunDir, Wait: time.Second, Version: "0.11.0"}
	h2.Start(ctx)
	if p, _ := st.Plugin("telegram"); p.Image != OfficialImage("telegram", "0.11.0") || p.Env["TELEGRAM_CHAT_ID"] != "1" {
		t.Fatalf("not upgraded: %+v", p)
	}

	// 0.12.0 has an image that never answers: the plugin stays on 0.11.0 and runs
	d.AddImage(OfficialImage("telegram", "0.12.0"))
	h3 := &Host{Docker: d, Store: st, RunDir: h.RunDir, Wait: 300 * time.Millisecond, Version: "0.12.0"}
	h3.Start(ctx)
	ls, _ := h3.List(ctx)
	if p, _ := st.Plugin("telegram"); p.Image != OfficialImage("telegram", "0.11.0") || len(ls) != 1 || ls[0].State != "running" {
		t.Fatalf("after a failed upgrade: %+v %+v", p, ls)
	}
	// and still delivers, through a host API that came back with it
	h3.Notify(pluginsdk.Notification{Text: "still here"})
}

func TestAnOfficialNameWithoutAnImage(t *testing.T) {
	h, d, _ := newHost(t)
	h.Version = "0.10.0"
	d.NoPull[OfficialImage("nope", "0.10.0")] = true
	if _, err := h.Install(context.Background(), h.Official(store.Plugin{Name: "nope"})); err == nil {
		t.Fatal("installed an official plugin that does not exist")
	}
}

// TestReserveCountsAgainstTheServer installs an official plugin whose manifest asks for a
// reserve below its limit: the container gets both, and counts the reserve; an admin's own
// memory without a reserve counts whole.
func TestReserveCountsAgainstTheServer(t *testing.T) {
	h, d, st := newHost(t)
	h.Version = "0.10.0"
	m := deliverManifest
	m.Reserve = 4 << 20
	d.officialImage("telegram", "0.10.0", m)
	ctx := context.Background()
	if _, err := h.Install(ctx, h.Official(store.Plugin{Name: "telegram"})); err != nil {
		t.Fatal(err)
	}
	c := d.ByName[ContainerName("telegram")].Config
	if c.Memory != 16<<20 || c.MemoryReservation != 4<<20 || c.Labels[runtime.LabelMemory] != "4194304" {
		t.Fatalf("memory %d, reservation %d, counted %s", c.Memory, c.MemoryReservation, c.Labels[runtime.LabelMemory])
	}
	if ls, _ := h.List(ctx); len(ls) != 1 || ls[0].Reserve != 4<<20 {
		t.Fatalf("list %+v", ls)
	}
	if _, err := h.Install(ctx, h.Official(store.Plugin{Name: "telegram", Memory: 64 << 20})); err != nil {
		t.Fatal(err)
	}
	if c := d.ByName[ContainerName("telegram")].Config; c.MemoryReservation != 0 || c.Labels[runtime.LabelMemory] != "67108864" {
		t.Fatalf("the admin's memory: reservation %d, counted %s", c.MemoryReservation, c.Labels[runtime.LabelMemory])
	}
	if p, _ := st.Plugin("telegram"); p.Counted() != 64<<20 {
		t.Fatalf("stored %+v", p)
	}
}
