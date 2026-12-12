package plugin

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	goruntime "runtime"
	"strings"
	"syscall"
	"time"

	"github.com/veksa/clowdr/internal/release"
	"github.com/veksa/clowdr/pluginsdk"
)

// clowdr's own plugins are released with clowdrd as binaries of their own, next to it:
// clowdr-plugin-<name>_linux_<arch>, in the release's signed checksums.txt. clowdrd downloads
// the one of its version, checks it like clowctl self-update does, and builds the plugin's image
// on the server: the binary alone, run as nobody, with an empty /data. No registry is involved,
// clowdrd carries none of their code, and a rollback builds the older image again.
//
// A clowdrd built from a working tree (a version that is not a release) takes the binaries from
// BinDir instead (a stand builds them there).

// officialRepo names the images clowdrd builds of its official plugins; they never leave the
// server.
const officialRepo = "clowdr.local/plugin-"

// defaultBinDir is where a clowdrd that is not a release finds its official plugins' binaries.
const defaultBinDir = "/usr/local/lib/clowdr/plugins"

// binaryInside is where the image has the plugin.
const binaryInside = "/plugin"

// OfficialUser is the user an official plugin runs as (nobody).
const OfficialUser = 65534

// labelBinary is the label with the sha256 of the binary an official image was built from.
const labelBinary = "io.clowdr.binary"

// buildOS is the system clowdrd was built for (tests pretend it is linux).
var buildOS = goruntime.GOOS

// binaryName is the release file of official plugin name for this server.
func binaryName(name string) string {
	return "clowdr-plugin-" + name + "_linux_" + goruntime.GOARCH
}

func (h *Host) binDir() string {
	if h.BinDir != "" {
		return h.BinDir
	}
	return defaultBinDir
}

func (h *Host) released() bool { return releaseRe.MatchString(h.Version) }

// releaseRe is the version of a released clowdrd; another is built from a working tree.
var releaseRe = regexp.MustCompile(`^\d+\.\d+\.\d+`)

// officialTag is the tag of this clowdrd's image of official plugin name: v<version> for a
// release; for a build of a working tree, its version and the hash of the binary in BinDir (two
// builds share a version).
func (h *Host) officialTag(name string) string {
	if h.released() {
		return "v" + h.Version
	}
	v := h.Version
	if v == "" {
		v = "dev"
	}
	if sum, ok := h.binarySum(filepath.Join(h.binDir(), binaryName(name))); ok {
		v += "-" + sum[:12]
	}
	return v
}

// binarySum is the hash of the binary at path, hashed again only when the file changed: every
// plugin ls and platform status asks for each official plugin's tag.
func (h *Host) binarySum(path string) (string, bool) {
	fi, err := os.Stat(path)
	if err != nil {
		return "", false
	}
	h.sumsMu.Lock()
	c, ok := h.sums[path]
	h.sumsMu.Unlock()
	if ok && c.size == fi.Size() && c.mod.Equal(fi.ModTime()) {
		return c.sum, true
	}
	sum, err := fileSum(path)
	if err != nil {
		return "", false
	}
	h.sumsMu.Lock()
	if h.sums == nil {
		h.sums = map[string]binSum{}
	}
	h.sums[path] = binSum{size: fi.Size(), mod: fi.ModTime(), sum: sum}
	h.sumsMu.Unlock()
	return sum, true
}

// binSum is the hash of a binary as it was when hashed.
type binSum struct {
	size int64
	mod  time.Time
	sum  string
}

// official is the name of the official plugin image ref is of, if it is one.
func official(ref string) (string, bool) {
	rest, ok := strings.CutPrefix(ref, officialRepo)
	if !ok {
		return "", false
	}
	name, _, ok := strings.Cut(rest, ":")
	return name, ok
}

// buildOfficial builds the image ref of official plugin name from its binary and loads it into
// docker.
func (h *Host) buildOfficial(ctx context.Context, ref, name string) error {
	if buildOS != "linux" {
		return fmt.Errorf("the official plugins run on a linux server, this clowdrd is for %s", buildOS)
	}
	h.log().Info("build the image of an official plugin", "plugin", name, "image", ref)
	path, done, err := h.officialBinary(ctx, name)
	if err != nil {
		return err
	}
	defer done()
	m, err := readManifest(ctx, path)
	if err != nil {
		return fmt.Errorf("%s: %w", binaryName(name), err)
	}
	if m.Name != name {
		return fmt.Errorf("%s is plugin %q", binaryName(name), m.Name)
	}
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(imageArchive(pw, ref, m, path)) }()
	err = h.Docker.ImageLoad(ctx, pr)
	pr.CloseWithError(err) // stops the writer when docker gave up
	if err != nil {
		return fmt.Errorf("build %s: %w", ref, err)
	}
	return nil
}

// officialBinary is the binary of official plugin name: downloaded from this clowdrd's release
// into a temporary folder that done removes, or the one in BinDir for a build of a working tree.
func (h *Host) officialBinary(ctx context.Context, name string) (string, func(), error) {
	file := binaryName(name)
	if !h.released() {
		path := filepath.Join(h.binDir(), file)
		if _, err := os.Stat(path); err != nil {
			return "", nil, fmt.Errorf("there is no official plugin %s for clowdrd %s, which is not a release (%w)", name, h.Version, err)
		}
		return path, func() {}, nil
	}
	src := h.Releases
	if src.Base == "" {
		var err error
		if src, err = release.Default(&http.Client{Timeout: 5 * time.Minute}); err != nil {
			return "", nil, err
		}
	}
	tag := "v" + h.Version
	sums, err := src.Sums(ctx, tag)
	if err != nil {
		return "", nil, fmt.Errorf("plugin %s: %w", name, err)
	}
	if _, ok := sums.Of(file); !ok {
		return "", nil, fmt.Errorf("there is no official plugin %s: release %s has no %s", name, tag, file)
	}
	if err := os.MkdirAll(h.tempDir(), 0o700); err != nil {
		return "", nil, err
	}
	dir, err := os.MkdirTemp(h.tempDir(), tempPrefix)
	if err != nil {
		return "", nil, err
	}
	done := func() { os.RemoveAll(dir) }
	path := filepath.Join(dir, file)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o755)
	if err == nil {
		err = src.Fetch(ctx, sums, file, f)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
	}
	if err != nil {
		done()
		return "", nil, fmt.Errorf("plugin %s of release %s: %w", name, tag, err)
	}
	return path, done, nil
}

// tempPrefix starts the folders officialBinary makes in TempDir.
const tempPrefix = "plugin-"

func (h *Host) tempDir() string {
	if h.TempDir != "" {
		return h.TempDir
	}
	return os.TempDir()
}

// cleanTemp removes what a build that clowdrd did not finish (it stopped) left in TempDir.
func (h *Host) cleanTemp() {
	if h.TempDir == "" {
		return
	}
	es, _ := os.ReadDir(h.TempDir)
	for _, e := range es {
		if strings.HasPrefix(e.Name(), tempPrefix) {
			os.RemoveAll(filepath.Join(h.TempDir, e.Name()))
		}
	}
}

// readManifest runs the plugin's binary with the argument "manifest", as nobody when clowdrd
// is root, with nothing of clowdrd's environment. On Linux it runs the file clowdrd opened,
// through /proc/self/fd: nobody need not reach the folder it is in.
var readManifest = func(ctx context.Context, path string) (pluginsdk.Manifest, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "manifest")
	if goruntime.GOOS == "linux" {
		f, err := os.Open(path)
		if err != nil {
			return pluginsdk.Manifest{}, err
		}
		defer f.Close()
		cmd.ExtraFiles = []*os.File{f} // fd 3 in the child
		cmd.Path = "/proc/self/fd/3"
	}
	cmd.Env = []string{}
	cmd.Dir = "/"
	if os.Geteuid() == 0 {
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: OfficialUser, Gid: OfficialUser}}
	}
	out, err := cmd.Output()
	if err != nil {
		return pluginsdk.Manifest{}, fmt.Errorf("print its manifest: %w", err)
	}
	var m pluginsdk.Manifest
	if err := json.Unmarshal(out, &m); err != nil {
		return pluginsdk.Manifest{}, fmt.Errorf("its manifest: %w", err)
	}
	return m, nil
}

func fileSum(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// imageArchive writes a `docker save` archive of image ref: one layer with the binary at path
// and /data, run as nobody, manifest m and the binary's sha256 in its labels.
func imageArchive(w io.Writer, ref string, m pluginsdk.Manifest, path string) error {
	// the layer is written twice: once for its digest, which the config names, then into the
	// archive; nothing of it is kept in memory or on disk
	h := sha256.New()
	size, sum, err := writeLayer(h, path)
	if err != nil {
		return err
	}
	digest := h.Sum(nil)
	mj, _ := json.Marshal(m)
	config, _ := json.Marshal(map[string]any{
		"architecture": goruntime.GOARCH,
		"os":           "linux",
		"config": map[string]any{
			"User":       fmt.Sprintf("%d:%d", OfficialUser, OfficialUser),
			"Entrypoint": []string{binaryInside},
			"Labels": map[string]string{
				pluginsdk.LabelManifest:            string(mj),
				labelBinary:                        sum,
				"org.opencontainers.image.source":  "https://github.com/veksa/clowdr",
				"org.opencontainers.image.version": m.Version,
			},
		},
		"rootfs": map[string]any{"type": "layers", "diff_ids": []string{"sha256:" + hex.EncodeToString(digest)}},
	})
	manifest, _ := json.Marshal([]map[string]any{{"Config": "config.json", "RepoTags": []string{ref}, "Layers": []string{"layer.tar"}}})

	tw := tar.NewWriter(w)
	if err := tarFile(tw, "config.json", config); err != nil {
		return err
	}
	if err := tw.WriteHeader(&tar.Header{Name: "layer.tar", Mode: 0o644, Size: size, ModTime: epoch, Typeflag: tar.TypeReg}); err != nil {
		return err
	}
	again := sha256.New()
	if _, _, err := writeLayer(io.MultiWriter(tw, again), path); err != nil {
		return err
	} else if !bytes.Equal(again.Sum(nil), digest) {
		return errors.New("the plugin's binary changed while its image was built")
	}
	if err := tarFile(tw, "manifest.json", manifest); err != nil {
		return err
	}
	return tw.Close()
}

// epoch is the time of every file in the image: the same binary makes the same layer.
var epoch = time.Unix(0, 0)

// writeLayer writes the layer's tar to w and returns its size and the sha256 of the binary.
func writeLayer(w io.Writer, path string) (size int64, sum string, err error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return 0, "", err
	}
	cw := &counter{w: w}
	tw := tar.NewWriter(cw)
	if err := tw.WriteHeader(&tar.Header{Name: "data/", Mode: 0o755, Uid: OfficialUser, Gid: OfficialUser, ModTime: epoch, Typeflag: tar.TypeDir}); err != nil {
		return 0, "", err
	}
	if err := tw.WriteHeader(&tar.Header{Name: strings.TrimPrefix(binaryInside, "/"), Mode: 0o755, Size: fi.Size(), ModTime: epoch, Typeflag: tar.TypeReg}); err != nil {
		return 0, "", err
	}
	bin := sha256.New()
	if n, err := io.Copy(io.MultiWriter(tw, bin), f); err != nil {
		return 0, "", err
	} else if n != fi.Size() {
		return 0, "", fmt.Errorf("%s changed while it was read", path)
	}
	if err := tw.Close(); err != nil {
		return 0, "", err
	}
	return cw.n, hex.EncodeToString(bin.Sum(nil)), nil
}

func tarFile(tw *tar.Writer, name string, b []byte) error {
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(b)), ModTime: epoch, Typeflag: tar.TypeReg}); err != nil {
		return err
	}
	_, err := tw.Write(b)
	return err
}

type counter struct {
	w io.Writer
	n int64
}

func (c *counter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}
