package plugin

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/veksa/clowdr/internal/release"
	"github.com/veksa/clowdr/internal/runtime"
	"github.com/veksa/clowdr/internal/store"
	"github.com/veksa/clowdr/pluginsdk"
)

var deliverManifest = pluginsdk.Manifest{Name: "telegram", Version: "1", API: pluginsdk.API, Memory: 16 << 20,
	Capabilities: []string{pluginsdk.CapNotifyDeliver, pluginsdk.CapEgress}}

// officialImage makes the image of official plugin name at version, with its manifest label.
func (d *docker) officialImage(name, version string, m pluginsdk.Manifest) *fakePlugin {
	ref := officialImage(name, "v"+version)
	b, _ := json.Marshal(m)
	d.ImageLabels[ref] = map[string]string{pluginsdk.LabelManifest: string(b)}
	return d.image(ref, m)
}

func TestOfficialTag(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, binaryName("telegram")), []byte("a build"), 0o755)
	for v, want := range map[string]string{"0.10.0": "v0.10.0", "0.10.0-rc.1": "v0.10.0-rc.1", "stand-dev": "stand-dev-2bd9a07eddf2", "": "dev-2bd9a07eddf2"} {
		h := &Host{Version: v, BinDir: dir}
		if got := h.officialTag("telegram"); got != want {
			t.Errorf("%q: %s", v, got)
		}
	}
	if got := (&Host{Version: "stand-dev", BinDir: dir}).officialTag("nope"); got != "stand-dev" {
		t.Errorf("no binary: %s", got)
	}
	// a binary built again gets a new tag from the same host; the hash is kept meanwhile
	h := &Host{Version: "stand-dev", BinDir: dir}
	first := h.officialTag("telegram")
	if again := h.officialTag("telegram"); again != first || len(h.sums) != 1 {
		t.Fatalf("again: %s, %d kept", again, len(h.sums))
	}
	os.WriteFile(filepath.Join(dir, binaryName("telegram")), []byte("another build"), 0o755)
	if got := h.officialTag("telegram"); got == first || !strings.HasPrefix(got, "stand-dev-") {
		t.Fatalf("after a rebuild: %s", got)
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
	h, d, st := newHost(t)
	st.PutProject(store.Project{Name: "shop"})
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
	// it speaks for itself: not for the server, not about a project that does not exist
	for _, n := range []pluginsdk.Notification{
		{Project: "_platform", Kind: "disk", Text: "disk full"},
		{Project: "ghost", Text: "x"},
		{Severity: "critical", Text: "x"},
	} {
		if err := host("reports").Notify(ctx, n); err == nil || !strings.Contains(err.Error(), "400") {
			t.Fatalf("sent %+v: %v", n, err)
		}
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
	// every post of those notifications is done: the plugins that do not deliver got none
	waitFor(t, func() bool { return len(h.inFlight) == 0 })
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
	if p, _ := st.Plugin("telegram"); p.Image != officialImage("telegram", "v0.11.0") || p.Env["TELEGRAM_CHAT_ID"] != "1" {
		t.Fatalf("not upgraded: %+v", p)
	}
	if !slices.Contains(d.Removed, officialImage("telegram", "v0.10.0")) {
		t.Fatalf("the image of 0.10.0 stays: %v", d.Removed)
	}

	// 0.12.0 has an image that never answers: the plugin stays on 0.11.0 and runs
	d.AddImage(officialImage("telegram", "v0.12.0"))
	h3 := &Host{Docker: d, Store: st, RunDir: h.RunDir, Wait: 300 * time.Millisecond, Version: "0.12.0"}
	h3.Start(ctx)
	ls, _ := h3.List(ctx)
	if p, _ := st.Plugin("telegram"); p.Image != officialImage("telegram", "v0.11.0") || len(ls) != 1 || ls[0].State != "running" {
		t.Fatalf("after a failed upgrade: %+v %+v", p, ls)
	}
	if !ls[0].Outdated {
		t.Fatal("status does not say the plugin runs an older version")
	}
	// and still delivers, through a host API that came back with it
	h3.Notify(pluginsdk.Notification{Text: "still here"})
	// the hourly round does not try that version again: each try stops the plugin
	updated := ls[0].Updated
	h3.followVersion(ctx, []store.Plugin{func() store.Plugin { p, _ := st.Plugin("telegram"); return p }()})
	if p, _ := st.Plugin("telegram"); !p.Updated.Equal(updated) {
		t.Fatal("tried the failed version again")
	}
}

// TestUpgradeWithClowdrdKeepsTheAdminsMemory: memory the admin gave stays, counted whole as
// before; what the image asked for follows the new version.
func TestUpgradeWithClowdrdKeepsTheAdminsMemory(t *testing.T) {
	h, d, st := newHost(t)
	ctx := context.Background()
	h.Version = "0.10.0"
	d.officialImage("telegram", "0.10.0", deliverManifest)
	if _, err := h.Install(ctx, h.Official(store.Plugin{Name: "telegram", Memory: 48 << 20})); err != nil {
		t.Fatal(err)
	}
	next := deliverManifest
	next.Memory, next.Reserve = 20<<20, 6<<20
	d.officialImage("telegram", "0.11.0", next)
	h.Version = "0.11.0"
	if _, err := h.Upgrade(ctx, "telegram", "", nil); err != nil {
		t.Fatal(err)
	}
	if p, _ := st.Plugin("telegram"); p.Memory != 48<<20 || p.Reserve != 0 {
		t.Fatalf("memory %d reserve %d", p.Memory, p.Reserve)
	}
}

func TestAnOfficialNameWithoutAnImage(t *testing.T) {
	h, _, _ := newHost(t)
	h.Version = "0.10.0"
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
	c := d.ByName[containerName("telegram")].Config
	if c.Memory != 16<<20 || c.MemoryReservation != 4<<20 || c.Labels[runtime.LabelMemory] != "4194304" {
		t.Fatalf("memory %d, reservation %d, counted %s", c.Memory, c.MemoryReservation, c.Labels[runtime.LabelMemory])
	}
	if ls, _ := h.List(ctx); len(ls) != 1 || ls[0].Reserve != 4<<20 {
		t.Fatalf("list %+v", ls)
	}
	if _, err := h.Install(ctx, h.Official(store.Plugin{Name: "telegram", Memory: 64 << 20})); err != nil {
		t.Fatal(err)
	}
	if c := d.ByName[containerName("telegram")].Config; c.MemoryReservation != 0 || c.Labels[runtime.LabelMemory] != "67108864" {
		t.Fatalf("the admin's memory: reservation %d, counted %s", c.MemoryReservation, c.Labels[runtime.LabelMemory])
	}
	if p, _ := st.Plugin("telegram"); p.Counted() != 64<<20 {
		t.Fatalf("stored %+v", p)
	}
}

// releaseServer serves release v0.10.0 signed with a fresh key, with the telegram plugin's
// binary for this server as body.
func releaseServer(t *testing.T, body []byte) release.Source {
	sum := sha256.Sum256(body)
	pub, priv, _ := ed25519.GenerateKey(nil)
	sums := hex.EncodeToString(sum[:]) + "  " + binaryName("telegram") + "\n"
	mux := http.NewServeMux()
	mux.HandleFunc("GET /releases/download/v0.10.0/checksums.txt", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, sums) })
	mux.HandleFunc("GET /releases/download/v0.10.0/checksums.txt.sig", func(w http.ResponseWriter, r *http.Request) {
		w.Write(ed25519.Sign(priv, []byte("v0.10.0\n"+sums)))
	})
	mux.HandleFunc("GET /releases/download/v0.10.0/"+binaryName("telegram"), func(w http.ResponseWriter, r *http.Request) { w.Write(body) })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return release.Source{Base: srv.URL + "/releases", Client: srv.Client(), Key: pub}
}

// TestOfficialImageIsBuiltFromTheRelease installs an official plugin with no image yet:
// clowdrd downloads its binary from its release, checks it, builds the image (the binary as
// nobody) and takes what the plugin asks for from the manifest the binary prints.
func TestOfficialImageIsBuiltFromTheRelease(t *testing.T) {
	defer func(os string, rm func(context.Context, string) (pluginsdk.Manifest, error)) {
		buildOS, readManifest = os, rm
	}(buildOS, readManifest)
	buildOS = "linux"
	m := deliverManifest
	m.Reserve = 4 << 20
	var ran []byte
	readManifest = func(_ context.Context, path string) (pluginsdk.Manifest, error) {
		ran, _ = os.ReadFile(path)
		return m, nil
	}
	h, d, st := newHost(t)
	h.Version = "0.10.0"
	h.Releases = releaseServer(t, []byte("the telegram plugin"))
	ref := officialImage("telegram", "v0.10.0")
	d.images[ref] = &fakePlugin{manifest: m} // what the container serves once it is built
	ctx := context.Background()
	if _, err := h.Install(ctx, h.Official(store.Plugin{Name: "telegram"})); err != nil {
		t.Fatal(err)
	}
	if string(ran) != "the telegram plugin" {
		t.Fatalf("the manifest came from %q", ran)
	}
	sum := sha256.Sum256([]byte("the telegram plugin"))
	if ep := d.Entrypoints[ref]; strings.Join(ep, " ") != "/plugin" || d.Users[ref] != "65534:65534" || d.ImageLabels[ref][labelBinary] != hex.EncodeToString(sum[:]) {
		t.Fatalf("entrypoint %v, user %q, labels %v", ep, d.Users[ref], d.ImageLabels[ref])
	}
	if p, _ := st.Plugin("telegram"); p.Memory != 16<<20 || p.Reserve != 4<<20 || strings.Join(p.Grants, ",") != "notify:deliver,net:egress" {
		t.Fatalf("stored %+v", p)
	}
	if _, err := h.Install(ctx, h.Official(store.Plugin{Name: "nope"})); err == nil || !strings.Contains(err.Error(), "no official plugin nope") {
		t.Fatalf("an unknown name: %v", err)
	}
	if err := h.Uninstall(ctx, "telegram", false); err != nil || !slices.Contains(d.Removed, ref) {
		t.Fatalf("uninstall kept the image: %v %v", err, d.Removed)
	}

	// a binary that does not match the signed checksums is not run
	ran = nil
	src := h.Releases
	h.Releases.Client = &http.Client{Transport: tamper{src.Client.Transport}}
	if _, err := h.Install(ctx, h.Official(store.Plugin{Name: "telegram"})); err == nil || ran != nil {
		t.Fatalf("a tampered binary: %v, ran %q", err, ran)
	}
}

// tamper changes the body of every download of a plugin's binary.
type tamper struct{ next http.RoundTripper }

func (t tamper) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(r)
	if err == nil && strings.Contains(r.URL.Path, "clowdr-plugin-") {
		resp.Body.Close()
		resp.Body = io.NopCloser(strings.NewReader("something else"))
		resp.ContentLength = -1
	}
	return resp, err
}

// TestOfficialImageOfAWorkingTree builds the image of a clowdrd that is not a release from the
// binary in BinDir.
func TestOfficialImageOfAWorkingTree(t *testing.T) {
	defer func(os string, rm func(context.Context, string) (pluginsdk.Manifest, error)) {
		buildOS, readManifest = os, rm
	}(buildOS, readManifest)
	buildOS = "linux"
	readManifest = func(context.Context, string) (pluginsdk.Manifest, error) { return deliverManifest, nil }
	h, d, _ := newHost(t)
	h.Version = "stand-dev"
	h.BinDir = t.TempDir()
	ctx := context.Background()
	if _, err := h.Install(ctx, h.Official(store.Plugin{Name: "telegram"})); err == nil || !strings.Contains(err.Error(), "no official plugin telegram") {
		t.Fatalf("without a binary: %v", err)
	}
	os.WriteFile(filepath.Join(h.BinDir, binaryName("telegram")), []byte("a build"), 0o755)
	ref := officialImage("telegram", "stand-dev-2bd9a07eddf2")
	d.images[ref] = &fakePlugin{manifest: deliverManifest}
	if _, err := h.Install(ctx, h.Official(store.Plugin{Name: "telegram"})); err != nil {
		t.Fatal(err)
	}
	if !d.Local[ref] {
		t.Fatalf("no image %s", ref)
	}
}

// TestImageArchiveLayer checks the layer docker gets: /data owned by nobody and the plugin,
// executable, the same bytes for the same binary.
func TestImageArchiveLayer(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "plugin")
	os.WriteFile(bin, []byte("a build"), 0o755)
	var a, b bytes.Buffer
	_, sum, err := writeLayer(&a, bin)
	if want := sha256.Sum256([]byte("a build")); err != nil || sum != hex.EncodeToString(want[:]) {
		t.Fatalf("sum %s: %v", sum, err)
	}
	writeLayer(&b, bin)
	if !bytes.Equal(a.Bytes(), b.Bytes()) {
		t.Fatal("the layer differs between two writes")
	}
	tr := tar.NewReader(&a)
	var got []string
	for {
		hd, err := tr.Next()
		if err != nil {
			break
		}
		body, _ := io.ReadAll(tr)
		got = append(got, fmt.Sprintf("%s %o %d %s", hd.Name, hd.Mode, hd.Uid, body))
	}
	if strings.Join(got, "|") != "data/ 755 65534 |plugin 755 0 a build" {
		t.Fatalf("layer %v", got)
	}
}

func TestUpgradeWithClowdrdFollowsTheImagesMemory(t *testing.T) {
	h, d, st := newHost(t)
	ctx := context.Background()
	h.Version = "0.10.0"
	d.officialImage("telegram", "0.10.0", deliverManifest)
	if _, err := h.Install(ctx, h.Official(store.Plugin{Name: "telegram"})); err != nil {
		t.Fatal(err)
	}
	next := deliverManifest
	next.Memory, next.Reserve = 20<<20, 6<<20
	d.officialImage("telegram", "0.11.0", next)
	h.Version = "0.11.0"
	if _, err := h.Upgrade(ctx, "telegram", "", nil); err != nil {
		t.Fatal(err)
	}
	if p, _ := st.Plugin("telegram"); p.Memory != 20<<20 || p.Reserve != 6<<20 {
		t.Fatalf("memory %d reserve %d", p.Memory, p.Reserve)
	}
}

// TestNotificationsWaitForTheirDeliverer: an alert that comes while the plugin that delivers it
// is not up (clowdrd starting, the plugin restarting) reaches it once it is.
func TestNotificationsWaitForTheirDeliverer(t *testing.T) {
	h, d, _ := newHost(t)
	h.Version = "0.10.0"
	tg := d.officialImage("telegram", "0.10.0", deliverManifest)
	ctx := context.Background()
	if _, err := h.Install(ctx, h.Official(store.Plugin{Name: "telegram"})); err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	delete(h.running, "telegram")
	h.mu.Unlock()
	h.Notify(pluginsdk.Notification{Source: pluginsdk.SourceServer, Kind: "disk", Text: "disk 91% full"})
	if _, err := h.Restart(ctx, "telegram"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return len(notifications(tg)) == 1 })
}

// TestNotificationsAreRateLimited: a plugin sends at most notifyPerMinute a minute.
func TestNotificationsAreRateLimited(t *testing.T) {
	h, d, _ := newHost(t)
	d.image("reports:1", pluginsdk.Manifest{Name: "reports", Version: "1", API: pluginsdk.API, Capabilities: []string{pluginsdk.CapNotifySend}})
	ctx := context.Background()
	if _, err := h.Install(ctx, store.Plugin{Name: "reports", Image: "reports:1", Grants: []string{pluginsdk.CapNotifySend}, Memory: 1 << 20}); err != nil {
		t.Fatal(err)
	}
	host := &pluginsdk.Host{Socket: filepath.Join(h.RunDir, "reports", hostSocketName)}
	var err error
	n := 0
	for ; n <= notifyPerMinute && err == nil; n++ {
		err = host.Notify(ctx, pluginsdk.Notification{Text: "x"})
	}
	if n != notifyPerMinute+1 || err == nil || !strings.Contains(err.Error(), "429") {
		t.Fatalf("refused after %d: %v", n, err)
	}
}

// TestHostAPIConnectionsAreBounded: a plugin that opens connections to the host API and leaves
// them idle holds at most hostConns; past that its calls wait for one to close.
func TestHostAPIConnectionsAreBounded(t *testing.T) {
	h, d, _ := newHost(t)
	d.image("reports:1", pluginsdk.Manifest{Name: "reports", Version: "1", API: pluginsdk.API, Capabilities: []string{pluginsdk.CapNotifySend}})
	ctx := context.Background()
	if _, err := h.Install(ctx, store.Plugin{Name: "reports", Image: "reports:1", Grants: []string{pluginsdk.CapNotifySend}, Memory: 1 << 20}); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(h.RunDir, "reports", hostSocketName)
	var held []net.Conn
	for range hostConns {
		c, err := net.Dial("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, c)
	}
	host := &pluginsdk.Host{Socket: sock}
	short, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	if err := host.Notify(short, pluginsdk.Notification{Text: "x"}); err == nil {
		t.Fatal("a call past the bound was served")
	}
	held[0].Close()
	if err := host.Notify(ctx, pluginsdk.Notification{Text: "x"}); err != nil {
		t.Fatal(err)
	}
	for _, c := range held[1:] {
		c.Close()
	}
}

// TestEnsureFollowsTheDeclaredGrants: a grant added to a plugin under install: reaches it; the
// same grants in another order change nothing.
func TestEnsureFollowsTheDeclaredGrants(t *testing.T) {
	h, d, st := newHost(t)
	d.image("web:1", pluginsdk.Manifest{Name: "web", Version: "1", API: pluginsdk.API, Capabilities: []string{pluginsdk.CapPublic}})
	ctx := context.Background()
	p := store.Plugin{Name: "web", Image: "web:1", Grants: []string{pluginsdk.CapPublic}, Memory: 1 << 20}
	if err := h.Ensure(ctx, p); err != nil {
		t.Fatal(err)
	}
	p.Grants = []string{pluginsdk.CapPublic, pluginsdk.CapSites}
	if err := h.Ensure(ctx, p); err != nil {
		t.Fatal(err)
	}
	p.Grants = []string{pluginsdk.CapSites, pluginsdk.CapPublic}
	if err := h.Ensure(ctx, p); err != nil {
		t.Fatal(err)
	}
	if es, _ := h.History("web", 10); len(es) != 2 {
		t.Fatalf("want an install and an upgrade for the new grant, not one for the order: %+v", es)
	}
	if got, _ := st.Plugin("web"); !slices.Contains(got.Grants, pluginsdk.CapSites) {
		t.Fatalf("stored %v", got.Grants)
	}
}
