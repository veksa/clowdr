package analytics

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/veksa/clowdr/internal/deploy/fake"
	"github.com/veksa/clowdr/internal/logs"
	"github.com/veksa/clowdr/internal/plugin"
	"github.com/veksa/clowdr/internal/store"
	"github.com/veksa/clowdr/pluginsdk"
)

// TestPluginFollowsTheStreams runs the analytics plugin behind clowdrd's plugin host, as the
// official plugin does: records written while it did not run are read back from the time it
// saved, and new ones arrive as they are stored.
func TestPluginFollowsTheStreams(t *testing.T) {
	dir := t.TempDir()
	run, err := os.MkdirTemp("", "an") // unix socket paths are short
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(run) })
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ls := &logs.Store{BufDir: filepath.Join(dir, "buf"), DataDir: filepath.Join(dir, "logs"), FlushBytes: 1 << 20, BufLimit: 8 << 20, Log: log}
	if err := ls.Open(); err != nil {
		t.Fatal(err)
	}
	defer ls.Close()
	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	st.PutProject(store.Project{Name: "shop"})

	lines := fixtureLines(t)
	k := logs.Key{Project: "shop", Kind: logs.KindAnalytics, Name: "server"}
	now := time.Now()
	// written while the plugin was away, after the time it saved
	if err := ls.Append(k, logs.Line{T: now.Add(-time.Minute).UnixNano(), L: lines[0]}); err != nil {
		t.Fatal(err)
	}
	m := &Manager{Dir: filepath.Join(dir, "analytics"), Log: log, Retention: func() time.Duration { return 365 * 24 * time.Hour }}
	defer m.Close()
	os.MkdirAll(m.Dir, 0o755)
	os.WriteFile(filepath.Join(m.Dir, FollowedFile), []byte(now.Add(-2*time.Minute).Format(time.RFC3339Nano)), 0o640)

	sock := filepath.Join(run, "p.sock")
	h := &plugin.Host{Docker: fake.NewDocker(), Store: st, Log: log, RunDir: run, Wait: 2 * time.Second, Streams: ls,
		Dev: map[string]string{"analytics": sock}}
	m.Logs = &HostLogs{Host: &pluginsdk.Host{Socket: sock + ".host"}, Log: log}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- Plugin(m, "test").Serve(ctx, sock) }()
	defer func() { cancel(); <-served }()
	h.Start(ctx)
	go m.Logs.(*HostLogs).Follow(ctx, m)

	seen := func(event string) bool {
		p, err := m.Project("shop")
		if err != nil {
			return false
		}
		var cat Catalog
		p.state.GetMeta("catalog", &cat)
		return cat.Events[event] != nil
	}
	deadline := time.Now().Add(15 * time.Second)
	for !seen(EventFirstOpen) {
		if time.Now().After(deadline) {
			t.Fatal("the record written while the plugin was away was not read back")
		}
		time.Sleep(50 * time.Millisecond)
	}
	// a new record, as the collector stores it
	live := logs.Line{T: time.Now().UnixNano(), L: lines[1]}
	ls.Append(k, live)
	for deadline = time.Now().Add(15 * time.Second); !seen("$session_start"); {
		if time.Now().After(deadline) {
			t.Fatal("a new record did not arrive")
		}
		h.Line(k, live) // until the follow call is open
		time.Sleep(50 * time.Millisecond)
	}
	if ss, err := m.Logs.Streams("shop", logs.KindAnalytics); err != nil || len(ss) != 1 || ss[0] != "server" {
		t.Fatalf("streams through the host API: %v", ss)
	}
	if m.Logs.DiskUsage(k) < 0 || len(m.Logs.Projects()) != 1 {
		t.Fatal("projects through the host API")
	}
}
