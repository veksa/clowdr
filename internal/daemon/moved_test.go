package daemon

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/veksa/clowdr/internal/analytics"
	"github.com/veksa/clowdr/internal/config"
	"github.com/veksa/clowdr/internal/deploy/fake"
	"github.com/veksa/clowdr/internal/plugin"
	"github.com/veksa/clowdr/internal/store"
)

func TestSeedNPM(t *testing.T) {
	root := t.TempDir()
	st, err := store.Open(filepath.Join(root, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if d, err := st.NPMDigest(); err != nil || d != "" {
		t.Fatalf("an empty registry has a digest: %q %v", d, err)
	}
	now := time.Now().UTC()
	err = st.UpdateNPMTokens(func([]store.NPMToken) ([]store.NPMToken, []string, error) {
		return []store.NPMToken{{ID: "t1", Name: "ci", Created: now}}, nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PublishNPM(store.NPMVersion{Name: "@shop/tool", Version: "1.0.0", SHA512: "ab", Published: now}, []string{"latest"}); err != nil {
		t.Fatal(err)
	}
	if err := st.AddNPMAudit(store.NPMAudit{Action: "publish", Package: "@shop/tool"}, store.NPMAudit{Action: "read", Package: "@shop/tool"}); err != nil {
		t.Fatal(err)
	}
	digest, err := st.NPMDigest()
	if err != nil || digest == "" {
		t.Fatal(digest, err)
	}
	files := filepath.Join(root, "npm", "tarballs")
	if err := os.MkdirAll(files, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(files, "ab"), []byte("tarball"), 0o644); err != nil {
		t.Fatal(err)
	}

	vol := filepath.Join(root, "volume")
	os.Mkdir(vol, 0o755)
	if err := seedNPM(st, root, vol); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(vol, "npm", "tarballs", "ab")); err != nil || string(b) != "tarball" {
		t.Fatalf("file: %q %v", b, err)
	}
	in, _ := os.Stat(filepath.Join(files, "ab"))
	out, _ := os.Stat(filepath.Join(vol, "npm", "tarballs", "ab"))
	if !os.SameFile(in, out) {
		t.Error("the file was copied, not linked")
	}
	check := func() {
		t.Helper()
		ps, err := store.Open(filepath.Join(vol, "state.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer ps.Close()
		if d, _ := ps.NPMDigest(); d != digest {
			t.Fatal("the plugin's registry differs from clowdrd's")
		}
		ts, _ := ps.NPMTokens()
		v, err := ps.NPMVersion("@shop/tool", "1.0.0")
		if len(ts) != 1 || err != nil || v.SHA512 != "ab" {
			t.Fatalf("%+v %+v %v", ts, v, err)
		}
		// the audit log goes on from where it was
		if err := ps.AddNPMAudit(store.NPMAudit{Action: "read"}); err != nil {
			t.Fatal(err)
		}
		if es, _ := ps.NPMAuditLog(10, nil); len(es) != 3 {
			t.Fatalf("audit %d", len(es))
		}
	}
	check()

	if err := st.MarkMoved("npm", digest); err != nil {
		t.Fatal(err)
	}
	if m, _ := st.Moved("npm"); m != digest {
		t.Fatal("marker")
	}
}

// TestSeedAnalytics copies every project's state.db (clowdrd and the plugin write their own
// after the move) and links the rollups, which are only ever replaced.
func TestSeedAnalytics(t *testing.T) {
	root := t.TempDir()
	from, to := filepath.Join(root, "analytics"), filepath.Join(root, "volume", "analytics")
	days := filepath.Join(from, "shop", "days")
	os.MkdirAll(days, 0o755)
	os.WriteFile(filepath.Join(from, "shop", "state.db"), []byte("state"), 0o600)
	os.WriteFile(filepath.Join(days, "2026-12-01.roll.zst"), []byte("rollup"), 0o640)
	started := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	if err := seedAnalytics(from, to, started); err != nil {
		t.Fatal(err)
	}
	same := func(rel string) bool {
		a, _ := os.Stat(filepath.Join(from, rel))
		b, err := os.Stat(filepath.Join(to, rel))
		if err != nil {
			t.Fatal(err)
		}
		return os.SameFile(a, b)
	}
	if same("shop/state.db") {
		t.Error("state.db was linked: both sides would write one file")
	}
	if !same("shop/days/2026-12-01.roll.zst") {
		t.Error("a rollup was copied, not linked")
	}
	b, _ := os.ReadFile(filepath.Join(to, analytics.FollowedFile))
	if strings.TrimSpace(string(b)) != "2026-12-11T09:59:00Z" {
		t.Errorf("followed: %q", b)
	}
}

// TestMoveToPlugins moves the data into the plugins' volumes at start: a plugin that does not
// come up leaves the move to the next start, and a move done once is not done again.
func TestMoveToPlugins(t *testing.T) {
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
	plat, _ := config.ParsePlatform([]byte(config.DefaultPlatform))
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx := context.Background()

	started := time.Now()
	if ws, _ := moveToPlugins(ctx, st, root, started, plugins, plat, log); len(ws) != 0 || len(d.Vols) != 0 {
		t.Fatalf("a server with nothing to move: %v, volumes %v", ws, d.Vols)
	}
	os.MkdirAll(filepath.Join(root, "analytics", "shop"), 0o755)
	if err := st.AddNPMAudit(store.NPMAudit{Action: "publish", Package: "@shop/tool"}); err != nil {
		t.Fatal(err)
	}
	if movePending(st, root, started, "npm") != true || movePending(st, root, started, "telegram") {
		t.Fatal("pending moves")
	}
	// the image never answers here: the data is in place, the move is not marked done
	ws, _ := moveToPlugins(ctx, st, root, started, plugins, plat, log)
	if len(ws) != 2 || !strings.Contains(ws[0], "npm plugin") || !strings.Contains(ws[1], "analytics plugin") {
		t.Fatalf("plugins that did not come up: %v", ws)
	}
	if _, err := os.Stat(filepath.Join(d.VolumeRoot, plugin.VolumeName("analytics"), "analytics", "shop")); err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(d.VolumeRoot, plugin.VolumeName("npm"), "state.db")
	if _, err := os.Stat(db); err != nil {
		t.Fatal(err)
	}
	if m, _ := st.Moved("npm"); m != "" {
		t.Fatal("a failed move is marked done")
	}
	// tried again at a later start, analytics are read back from the first one: no clowdrd
	// indexed what came in between
	moveToPlugins(ctx, st, root, started.Add(time.Hour), plugins, plat, log)
	b, _ := os.ReadFile(filepath.Join(d.VolumeRoot, plugin.VolumeName("analytics"), "analytics", analytics.FollowedFile))
	if want := started.Add(-time.Minute).UTC().Format(time.RFC3339Nano) + "\n"; string(b) != want {
		t.Fatalf("followed from %q, want %q", b, want)
	}
	digest, _ := st.NPMDigest()
	st.MarkMoved("npm", digest)
	since, _ := st.MovingSince("analytics", started)
	st.MarkMoved("analytics", since.Format(time.RFC3339))
	os.Remove(db)
	if movePending(st, root, started, "npm") || movePending(st, root, started, "analytics") {
		t.Fatal("a move done is pending")
	}
	if ws, _ := moveToPlugins(ctx, st, root, started, plugins, plat, log); len(ws) != 0 {
		t.Fatal(ws)
	}
	if _, err := os.Stat(db); err == nil {
		t.Fatal("moved again")
	}
	if ws := changedSinceMove(st); len(ws) != 0 {
		t.Fatal(ws)
	}

	// an older clowdrd ran again (a rollback) and took a publish: platform status says so, and
	// while the plugin is installed its own data stays
	if err := st.AddNPMAudit(store.NPMAudit{Action: "publish", Package: "@shop/other"}); err != nil {
		t.Fatal(err)
	}
	if ws := changedSinceMove(st); len(ws) != 1 || !strings.Contains(ws[0], "plugin rm npm --purge") {
		t.Fatalf("changed since the move: %v", ws)
	}
	st.PutPlugin(store.Plugin{Name: "npm", Official: true, Memory: 1 << 20})
	if ws, _ := moveToPlugins(ctx, st, root, started, plugins, plat, log); len(ws) != 0 {
		t.Fatal(ws)
	}
	if _, err := os.Stat(db); err == nil {
		t.Fatal("moved over the installed plugin's data")
	}
	// removed without its data: the volume holds the earlier move, so nothing moves, the
	// plugin is not installed again behind the admin's back and the warning stays
	st.DeletePlugin("npm")
	if ws, _ := moveToPlugins(ctx, st, root, started, plugins, plat, log); len(ws) != 0 {
		t.Fatal(ws)
	}
	if _, err := st.Plugin("npm"); err == nil || len(changedSinceMove(st)) != 1 {
		t.Fatalf("after a removal without its data: %v, %v", err, changedSinceMove(st))
	}
	// removed with its data, the plugin gets the whole registry again
	os.RemoveAll(filepath.Join(d.VolumeRoot, plugin.VolumeName("npm")))
	moveToPlugins(ctx, st, root, started, plugins, plat, log)
	if _, err := os.Stat(db); err != nil {
		t.Fatal("not moved again after the plugin was removed with its data:", err)
	}
}

// TestWarningsOfATryAgain: a move that succeeds on a later try takes its warning away; the
// other warnings stay.
func TestWarningsOfATryAgain(t *testing.T) {
	var w startWarnings
	w.set("nginx", []string{"nginx config"})
	w.set("moves", []string{"npm did not move"})
	if got := strings.Join(w.all(), "|"); got != "nginx config|npm did not move" {
		t.Fatal(got)
	}
	w.set("moves", nil)
	if got := strings.Join(w.all(), "|"); got != "nginx config" {
		t.Fatal(got)
	}
}

// TestRoomForAMove: a move refuses to start when what it copies would leave the disk fuller than
// a push allows; on one disk only the files it must copy count, on another all of them.
func TestRoomForAMove(t *testing.T) {
	defer func(df func(string) (int64, int64, bool), sd func(string, string) bool) { diskFree, sameDisk = df, sd }(diskFree, sameDisk)
	src := t.TempDir()
	os.WriteFile(filepath.Join(src, "state.db"), make([]byte, 1<<20), 0o644)
	os.WriteFile(filepath.Join(src, "rollup"), make([]byte, 4<<20), 0o644)
	isDB := func(p string) bool { return filepath.Base(p) == "state.db" }
	diskFree = func(string) (int64, int64, bool) { return 256<<20 + 2<<20, 10 << 30, true }
	sameDisk = func(string, string) bool { return true }
	if err := roomFor(src, t.TempDir(), isDB, 0); err != nil {
		t.Fatalf("1 MB to copy on one disk: %v", err)
	}
	sameDisk = func(string, string) bool { return false }
	if err := roomFor(src, t.TempDir(), isDB, 0); err == nil || !strings.Contains(err.Error(), "free some") {
		t.Fatalf("5 MB to copy onto another disk: %v", err)
	}
	if err := roomFor(filepath.Join(src, "none"), t.TempDir(), nil, 3<<20); err == nil {
		t.Fatal("the extra bytes are not counted")
	}
}

// TestMarkMoveStart: the first start with analytics to move records its time, before any line is
// collected; a later start, the move still not run, keeps it; a server without analytics records
// nothing.
func TestMarkMoveStart(t *testing.T) {
	root := t.TempDir()
	st, err := store.Open(filepath.Join(root, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	first := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := markMoveStart(st, root, first); err != nil {
		t.Fatal(err)
	}
	if since, _ := st.MovingSince("analytics", first.Add(time.Hour)); !since.Equal(first.Add(time.Hour)) {
		t.Fatalf("recorded without analytics: %v", since)
	}
	st2Dir := t.TempDir()
	st2, _ := store.Open(filepath.Join(st2Dir, "state.db"))
	defer st2.Close()
	os.MkdirAll(filepath.Join(st2Dir, "analytics", "shop"), 0o755)
	markMoveStart(st2, st2Dir, first)
	markMoveStart(st2, st2Dir, first.Add(time.Hour)) // stopped before the move, started again
	if since, _ := st2.MovingSince("analytics", first.Add(2*time.Hour)); !since.Equal(first) {
		t.Fatalf("since %v, want the first start", since)
	}
}
