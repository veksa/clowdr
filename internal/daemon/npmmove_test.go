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

	// a second move keeps the plugin's state of before aside
	if err := seedNPM(st, root, vol); err != nil {
		t.Fatal(err)
	}
	check()
	entries, _ := os.ReadDir(vol)
	aside := 0
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "state.db.before-") {
			aside++
		}
	}
	if aside != 1 {
		t.Fatalf("%d states kept aside: %v", aside, entries)
	}

	if err := st.MarkNPMMoved(digest); err != nil {
		t.Fatal(err)
	}
	if m, _ := st.NPMMoved(); m != digest {
		t.Fatal("marker")
	}
}

// TestMoveNPM moves the registry into the npm plugin's volume at start: a plugin that does not
// come up leaves the move to the next start, and a move done once is not done again.
func TestMoveNPM(t *testing.T) {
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

	if err := moveNPM(ctx, st, root, plugins, plat, log); err != nil || len(d.Vols) != 0 {
		t.Fatalf("a server with no registry: %v, volumes %v", err, d.Vols)
	}
	if err := st.AddNPMAudit(store.NPMAudit{Action: "publish", Package: "@shop/tool"}); err != nil {
		t.Fatal(err)
	}
	// the image never answers here: the data is in place, the move is not marked done
	if err := moveNPM(ctx, st, root, plugins, plat, log); err == nil || !strings.Contains(err.Error(), "npm plugin") {
		t.Fatalf("a plugin that did not come up: %v", err)
	}
	db := filepath.Join(d.VolumeRoot, plugin.VolumeName("npm"), "state.db")
	if _, err := os.Stat(db); err != nil {
		t.Fatal(err)
	}
	if m, _ := st.NPMMoved(); m != "" {
		t.Fatal("a failed move is marked done")
	}
	digest, _ := st.NPMDigest()
	st.MarkNPMMoved(digest)
	os.Remove(db)
	if err := moveNPM(ctx, st, root, plugins, plat, log); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(db); err == nil {
		t.Fatal("moved again")
	}
}
