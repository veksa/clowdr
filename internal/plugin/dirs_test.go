package plugin

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"runtime"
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
	c := d.ByName[ContainerName("ota")]
	delete(c.Config.Labels, labelLayout)
	p, _ := h.Store.Plugin("ota")
	if err := h.ensure(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if d.ByName[ContainerName("ota")].Config.Labels[labelLayout] != layout {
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
