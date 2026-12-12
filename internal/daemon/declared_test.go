package daemon

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/veksa/clowdr/internal/config"
	"github.com/veksa/clowdr/internal/deploy/fake"
	"github.com/veksa/clowdr/internal/plugin"
	"github.com/veksa/clowdr/internal/store"
	"github.com/veksa/clowdr/pluginsdk"
)

// TestWantedPlugins: what platform.yml declares, and the official plugins it configures without
// an install: entry, which keep what the admin gave them besides that config.
func TestWantedPlugins(t *testing.T) {
	plat, err := config.ParsePlatform([]byte(`
domain: example.com
npm:
  publish: true
analytics:
  rollup_cache: 128m
notify:
  telegram: { token: "t", chat_id: "c" }
install:
  ota:
    image: ghcr.io/acme/ota:1
    grants: [http:public]
    memory: 32m
    config: { channel: prod }
`))
	if err != nil {
		t.Fatal(err)
	}
	installed := []store.Plugin{
		// installed by hand with its own environment and memory: it keeps both and gets
		// platform.yml's config in place of the one it had
		{Name: "npm", Official: true, Memory: 300 << 20, Env: map[string]string{"A": "1", pluginsdk.EnvConfig: `{"old":true}`}},
		{Name: "reports", Image: "reports:1"}, // not declared: left alone
	}
	ps, errs := wantedPlugins(plat, installed)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	by := map[string]store.Plugin{}
	for _, p := range ps {
		by[p.Name] = p
	}
	if len(ps) != 4 || by["reports"].Name != "" {
		t.Fatalf("wanted %+v", ps)
	}
	npm := by["npm"]
	var cfg config.NPMPluginConfig
	if err := json.Unmarshal([]byte(npm.Env[pluginsdk.EnvConfig]), &cfg); err != nil || !cfg.NPM.Publish || npm.Env["A"] != "1" || npm.Memory != 300<<20 {
		t.Fatalf("npm %+v: %v", npm, err)
	}
	if a := by["analytics"]; a.Memory != 128<<20+config.AnalyticsHeadroom || a.Image != "" {
		t.Fatalf("analytics %+v", a)
	}
	if tg := by["telegram"]; tg.Env["TELEGRAM_TOKEN"] != "t" || tg.Env["TELEGRAM_CHAT_ID"] != "c" {
		t.Fatalf("telegram %+v", tg)
	}
	if ota := by["ota"]; ota.Image != "ghcr.io/acme/ota:1" || ota.Memory != 32<<20 || ota.Env[pluginsdk.EnvConfig] != `{"channel":"prod"}` || len(ota.Grants) != 1 {
		t.Fatalf("ota %+v", ota)
	}
}

// TestSettleInstallsOthersWhileAMoveFails: a move that fails (here: the analytics plugin never
// comes up) holds back only its own plugin; telegram, which delivers the alerts, is still
// installed, and settle asks to be run again.
func TestSettleInstallsOthersWhileAMoveFails(t *testing.T) {
	root := t.TempDir()
	st, err := store.Open(filepath.Join(root, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	run, err := os.MkdirTemp("", "cp") // unix socket paths are short
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(run) })
	d := fake.NewDocker()
	d.VolumeRoot = filepath.Join(root, "volumes")
	plugins := &plugin.Host{Docker: d, Store: st, RunDir: run, Wait: 100 * time.Millisecond, Version: "0.10.0"}
	plat, err := config.ParsePlatform([]byte(`notify: {telegram: {token: "t", chat_id: "c"}}`))
	if err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Join(root, "analytics", "shop"), 0o755)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	var w startWarnings
	if !settle(context.Background(), st, root, time.Now(), plugins, plat, log, &w) {
		t.Fatal("a failed move is not tried again")
	}
	if es, _ := plugins.History("telegram", 10); len(es) != 1 || es[0].Action != "install" {
		t.Fatalf("telegram was not installed while the analytics move failed: %+v", es)
	}
	if len(w.all()) != 1 {
		t.Fatalf("warnings %v", w.all())
	}
}

func TestSettleAfter(t *testing.T) {
	if settleAfter(0) != time.Minute || settleAfter(100) != time.Hour {
		t.Fatal(settleAfter(0), settleAfter(100))
	}
}
