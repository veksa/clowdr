package plugin

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/veksa/clowdr/internal/store"
	"github.com/veksa/clowdr/pluginsdk"
)

var telegramManifest = pluginsdk.Manifest{Name: "telegram", Version: "1", API: pluginsdk.API, Capabilities: []string{pluginsdk.CapAlerts, pluginsdk.CapEgress}}

func TestOfficialImage(t *testing.T) {
	for v, want := range map[string]string{"0.10.0": "ghcr.io/veksa/clowdr-telegram:v0.10.0", "0.10.0-rc.1": "ghcr.io/veksa/clowdr-telegram:v0.10.0-rc.1", "stand-dev": "ghcr.io/veksa/clowdr-telegram:stand-dev"} {
		if got := OfficialImage("telegram", v); got != want {
			t.Errorf("%s: %s", v, got)
		}
	}
}

func TestAlertsReachOnlyPluginsThatTakeThem(t *testing.T) {
	h, d, _ := newHost(t)
	h.Version = "0.10.0"
	tg := d.image(OfficialImage("telegram", "0.10.0"), telegramManifest)
	ota := d.image("ota:1", otaManifest)
	if _, err := h.Install(context.Background(), h.Official(store.Plugin{Name: "telegram", Env: map[string]string{"TELEGRAM_TOKEN": "t"}})); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Install(context.Background(), store.Plugin{Name: "ota", Image: "ota:1", Grants: pluginsdk.Capabilities, Memory: 1 << 20}); err != nil {
		t.Fatal(err)
	}
	h.Alert(pluginsdk.Alert{Project: "shop", Service: "api", Kind: "crash", Severity: "error", Message: "exited with 1", Detail: "panic"})
	waitFor(t, func() bool { return strings.Contains(strings.Join(tg.eventKinds(), ","), pluginsdk.EventAlert) })
	tg.mu.Lock()
	var got *pluginsdk.Alert
	for _, e := range tg.events {
		if e.Kind == pluginsdk.EventAlert {
			got = e.Alert
		}
	}
	tg.mu.Unlock()
	if got == nil || got.Project != "shop" || got.Detail != "panic" {
		t.Fatalf("%+v", got)
	}
	time.Sleep(50 * time.Millisecond)
	if strings.Contains(strings.Join(ota.eventKinds(), ","), pluginsdk.EventAlert) {
		t.Fatal("a plugin without events:alerts got an alert")
	}
}

func TestOfficialPluginsFollowClowdrd(t *testing.T) {
	h, d, st := newHost(t)
	h.Version = "0.10.0"
	d.image(OfficialImage("telegram", "0.10.0"), telegramManifest)
	env := map[string]string{"TELEGRAM_TOKEN": "t", "TELEGRAM_CHAT_ID": "1"}
	if err := h.Adopt(context.Background(), "telegram", env); err != nil {
		t.Fatal(err)
	}
	p, err := st.Plugin("telegram")
	if err != nil || !p.Official || p.Memory != 16<<20 || strings.Join(p.Grants, ",") != "events:alerts,net:egress" {
		t.Fatalf("%+v %v", p, err)
	}
	installed := p.Updated
	if err := h.Adopt(context.Background(), "telegram", env); err != nil {
		t.Fatal(err)
	}
	if p, _ := st.Plugin("telegram"); !p.Updated.Equal(installed) {
		t.Fatal("adopting it again reinstalled it")
	}

	// clowdrd 0.11.0 starts: the plugin moves to its image
	d.image(OfficialImage("telegram", "0.11.0"), telegramManifest)
	h2 := &Host{Docker: d, Store: st, RunDir: h.RunDir, Wait: time.Second, Version: "0.11.0"}
	h2.Start(context.Background())
	if p, _ := st.Plugin("telegram"); p.Image != OfficialImage("telegram", "0.11.0") || p.Env["TELEGRAM_CHAT_ID"] != "1" {
		t.Fatalf("not upgraded: %+v", p)
	}

	// 0.12.0 has no image to pull: the plugin stays on 0.11.0 and runs
	h3 := &Host{Docker: d, Store: st, RunDir: h.RunDir, Wait: time.Second, Version: "0.12.0"}
	h3.Start(context.Background())
	ls, _ := h3.List(context.Background())
	if p, _ := st.Plugin("telegram"); p.Image != OfficialImage("telegram", "0.11.0") || len(ls) != 1 || ls[0].State != "running" {
		t.Fatalf("after a failed upgrade: %+v %+v", p, ls)
	}
}

func TestAdoptLeavesAnAdminsOwnPluginAlone(t *testing.T) {
	h, d, st := newHost(t)
	h.Version = "0.10.0"
	d.image("my/telegram:1", telegramManifest)
	if _, err := h.Install(context.Background(), store.Plugin{Name: "telegram", Image: "my/telegram:1", Grants: pluginsdk.Capabilities, Memory: 1 << 20}); err != nil {
		t.Fatal(err)
	}
	if err := h.Adopt(context.Background(), "telegram", map[string]string{"TELEGRAM_TOKEN": "x"}); err != nil {
		t.Fatal(err)
	}
	if p, _ := st.Plugin("telegram"); p.Image != "my/telegram:1" {
		t.Fatal("replaced the admin's plugin")
	}
}
