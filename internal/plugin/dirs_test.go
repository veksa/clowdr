package plugin

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"

	"github.com/veksa/clowdr/internal/store"
)

// TestPluginFoldersReplaceWhatAPluginLeft: a container of an older clowdrd could write to its
// whole folder; a link it left where clowdrd makes the socket folder is replaced, not followed,
// and such a container is made again with the new folders.
func TestPluginFoldersReplaceWhatAPluginLeft(t *testing.T) {
	h, d, _ := newHost(t)
	outside := t.TempDir()
	dir := filepath.Join(h.RunDir, "ota")
	os.MkdirAll(dir, 0o777)
	if err := os.Symlink(outside, filepath.Join(dir, sockDirName)); err != nil {
		t.Fatal(err)
	}
	d.image("ghcr.io/acme/ota:1", otaManifest)
	if _, err := h.Install(context.Background(), store.Plugin{Name: "ota", Image: "ghcr.io/acme/ota:1", Grants: otaManifest.Capabilities, Memory: 24 << 20}); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(filepath.Join(dir, sockDirName)); err != nil || !fi.IsDir() {
		t.Fatalf("socket folder %v %v", fi, err)
	}
	if fi, _ := os.Stat(outside); fi.Mode().Perm() == 0o777 {
		t.Fatal("the folder behind the link was changed")
	}
	for path, want := range map[string]os.FileMode{h.RunDir: 0o700, dir: 0o755} {
		if fi, _ := os.Stat(path); fi.Mode().Perm() != want {
			t.Fatalf("%s is %v, want %v", path, fi.Mode().Perm(), want)
		}
	}

	// a container without the layout label is made again
	c := d.ByName[containerName("ota")]
	delete(c.Config.Labels, labelLayout)
	p, _ := h.Store.Plugin("ota")
	if err := h.ensure(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if d.ByName[containerName("ota")].Config.Labels[labelLayout] != layout {
		t.Fatal("an old container was kept")
	}
}

// TestDialRefusesALink: a plugin that puts a link to another socket of the host where its own
// should be gets no connection through it.
func TestDialRefusesALink(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("plugins run on Linux")
	}
	dir, err := os.MkdirTemp("", "dl")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	target := filepath.Join(dir, "other.sock")
	l, err := net.Listen("unix", target)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	link := filepath.Join(dir, socketName)
	os.Symlink(target, link)
	if c, err := dialSocket(context.Background(), link); err == nil {
		c.Close()
		t.Fatal("dialled through a link")
	}
	c, err := dialSocket(context.Background(), target)
	if err != nil {
		t.Fatalf("the socket itself: %v", err)
	}
	c.Close()
}

// TestSeedFillsAVolumeOnce: an empty volume is filled; one filled before is the plugin's and
// left alone; one with the plugin's own data is refused; what a try that failed halfway left
// (a link among it) is cleared, never written through.
func TestSeedFillsAVolumeOnce(t *testing.T) {
	h, d, _ := newHost(t)
	d.VolumeRoot = t.TempDir()
	vol := filepath.Join(d.VolumeRoot, VolumeName("npm"))
	write := func(dir string) error {
		if err := os.MkdirAll(filepath.Join(dir, "npm"), 0o755); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dir, "npm", "a.tgz"), []byte("x"), 0o644)
	}
	ctx := context.Background()
	if seeded, err := h.Seed(ctx, "npm", 65534, 65534, write); err != nil || !seeded {
		t.Fatalf("an empty volume: %v %v", seeded, err)
	}
	os.WriteFile(filepath.Join(vol, "npm", "b.tgz"), []byte("published since"), 0o644)
	if seeded, err := h.Seed(ctx, "npm", 65534, 65534, write); err != nil || seeded {
		t.Fatalf("a volume filled before: %v %v", seeded, err)
	}
	if _, err := os.Stat(filepath.Join(vol, "npm", "b.tgz")); err != nil {
		t.Fatal("what the plugin wrote since is gone")
	}

	other := filepath.Join(d.VolumeRoot, VolumeName("analytics"))
	os.MkdirAll(other, 0o755)
	os.WriteFile(filepath.Join(other, "state.db"), []byte("its own"), 0o644)
	if _, err := h.Seed(ctx, "analytics", 65534, 65534, write); !errors.Is(err, ErrOwnData) {
		t.Fatalf("a volume with the plugin's own data: %v", err)
	}

	outside := t.TempDir()
	third := filepath.Join(d.VolumeRoot, VolumeName("third"))
	os.MkdirAll(third, 0o755)
	os.WriteFile(filepath.Join(third, seedingFile), nil, 0o644)
	os.Symlink(outside, filepath.Join(third, "npm"))
	if seeded, err := h.Seed(ctx, "third", 65534, 65534, write); err != nil || !seeded {
		t.Fatalf("after a failed try: %v %v", seeded, err)
	}
	if es, _ := os.ReadDir(outside); len(es) != 0 {
		t.Fatalf("written outside the volume: %v", es)
	}
	if _, err := os.Stat(filepath.Join(third, seedingFile)); err == nil {
		t.Fatal("still marked as being filled")
	}

	// a fill that fails (a full disk) leaves nothing of it behind, only the mark to start over
	fourth := filepath.Join(d.VolumeRoot, VolumeName("fourth"))
	full := func(dir string) error {
		write(dir)
		return errors.New("no space left on device")
	}
	if _, err := h.Seed(ctx, "fourth", 65534, 65534, full); err == nil {
		t.Fatal("a failed fill succeeded")
	}
	if es, _ := os.ReadDir(fourth); len(es) != 1 || es[0].Name() != seedingFile {
		t.Fatalf("left after a failed fill: %v", es)
	}
}

func TestLinkedTellsASharedFile(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	os.WriteFile(a, []byte("x"), 0o600)
	if linked(a) {
		t.Fatal("a file of its own")
	}
	os.Link(a, b)
	if !linked(a) || !linked(b) {
		t.Fatal("a file with two names")
	}
}

// TestGiveAwayKeepsSharedFilesRoots: a file the volume shares with clowdrd's own data stays
// root's and becomes readable; the rest goes to the plugin's user. Only root gives files away.
func TestGiveAwayKeepsSharedFilesRoots(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	dir, own := t.TempDir(), t.TempDir()
	orig := filepath.Join(own, "orig")
	os.WriteFile(orig, []byte("x"), 0o600)
	os.Link(orig, filepath.Join(dir, "shared"))
	os.WriteFile(filepath.Join(dir, "copy"), []byte("y"), 0o600)
	if err := giveAway(dir, 65534, 65534); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(orig)
	if st := fi.Sys().(*syscall.Stat_t); st.Uid != 0 || fi.Mode().Perm() != 0o644 {
		t.Fatalf("the original: uid %d mode %v", st.Uid, fi.Mode().Perm())
	}
	fi, _ = os.Stat(filepath.Join(dir, "copy"))
	if st := fi.Sys().(*syscall.Stat_t); st.Uid != 65534 {
		t.Fatalf("a file of its own: uid %d", st.Uid)
	}
}

// TestManifestOfABinaryNobodyCannotReach: clowdrd downloads into a folder only root reaches and
// runs the binary as nobody through the file it opened.
func TestManifestOfABinaryNobodyCannotReach(t *testing.T) {
	if runtime.GOOS != "linux" || os.Geteuid() != 0 {
		t.Skip("needs root on linux")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "only-root")
	os.Mkdir(dir, 0o700)
	bin := filepath.Join(dir, "clowdr-plugin-telegram")
	b, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, b, 0o755); err != nil {
		t.Fatal(err)
	}
	m, err := readManifest(context.Background(), bin)
	if err != nil || m.Name != "telegram" {
		t.Fatalf("%+v %v", m, err)
	}
}
