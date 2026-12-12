package plugin

import (
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/veksa/clowdr/internal/logs"
	"github.com/veksa/clowdr/internal/store"
	"github.com/veksa/clowdr/pluginsdk"
)

// TestLogsThroughTheHostAPI reads, follows and appends to the projects' streams as a plugin,
// and only with the grants for it.
func TestLogsThroughTheHostAPI(t *testing.T) {
	h, d, st := newHost(t)
	dir := t.TempDir()
	ls := &logs.Store{BufDir: filepath.Join(dir, "buf"), DataDir: filepath.Join(dir, "data"), FlushBytes: 1 << 20, BufLimit: 8 << 20}
	if err := ls.Open(); err != nil {
		t.Fatal(err)
	}
	defer ls.Close()
	h.Streams = ls
	st.PutProject(store.Project{Name: "shop"})
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	an := logs.Key{Project: "shop", Kind: logs.KindAnalytics, Name: "web"}
	ls.Append(an, logs.Line{T: t0.UnixNano(), L: `{"$":"analytics","e":"a"}`}, logs.Line{T: t0.Add(time.Minute).UnixNano(), L: `{"$":"analytics","e":"b"}`})
	ls.Append(logs.Key{Project: "shop", Kind: logs.KindApp, Name: "web"}, logs.Line{T: t0.UnixNano(), L: "started"})
	ls.Append(logs.Key{Project: logs.Platform, Kind: logs.KindApp, Name: "clowdrd"}, logs.Line{T: t0.UnixNano(), L: "secret"})

	d.image("an:1", pluginsdk.Manifest{Name: "an", Version: "1", API: pluginsdk.API, Capabilities: []string{pluginsdk.CapLogsRead, pluginsdk.CapLogsWrite}})
	d.image("other:1", pluginsdk.Manifest{Name: "other", Version: "1", API: pluginsdk.API, Capabilities: []string{pluginsdk.CapPublic}})
	ctx := context.Background()
	for _, p := range []store.Plugin{
		{Name: "an", Image: "an:1", Grants: []string{pluginsdk.CapLogsRead, pluginsdk.CapLogsWrite}, Memory: 1 << 20},
		{Name: "other", Image: "other:1", Grants: []string{pluginsdk.CapPublic}, Memory: 1 << 20},
	} {
		if _, err := h.Install(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	host := &pluginsdk.Host{Socket: filepath.Join(h.RunDir, "an", hostSocketName)}

	ss, err := host.LogStreams(ctx, "", "")
	if err != nil || len(ss) != 2 {
		t.Fatalf("streams: %+v %v", ss, err)
	}
	ss, _ = host.LogStreams(ctx, "", logs.KindAnalytics)
	if len(ss) != 1 || ss[0].Project != "shop" || ss[0].Name != "web" {
		t.Fatalf("analytics streams: %+v", ss)
	}
	var got []string
	err = host.ReadLog(ctx, ss[0], pluginsdk.LogQuery{Since: t0.Add(30 * time.Second), Contains: "analytics"}, func(l pluginsdk.LogLine) { got = append(got, l.L) })
	if err != nil || len(got) != 1 || !strings.Contains(got[0], `"b"`) {
		t.Fatalf("read: %q %v", got, err)
	}
	if err := host.ReadLog(ctx, pluginsdk.LogStream{Project: logs.Platform, Kind: logs.KindApp, Name: "clowdrd"}, pluginsdk.LogQuery{}, func(pluginsdk.LogLine) {}); err == nil {
		t.Fatal("the server's own stream was read")
	}
	if err := host.ReadLog(ctx, pluginsdk.LogStream{Project: "shop", Kind: logs.KindApp, Name: "../../x"}, pluginsdk.LogQuery{}, func(pluginsdk.LogLine) {}); err == nil {
		t.Fatal("a path out of the store was read")
	}
	for _, q := range [][2]string{{"_platform", ""}, {"..", ""}, {"shop/../_platform", ""}, {"", "../x"}} {
		if ss, err := host.LogStreams(ctx, q[0], q[1]); err == nil {
			t.Errorf("listed %q %q: %+v", q[0], q[1], ss)
		}
	}

	// follow: lines of the kind as they arrive, nothing of another kind or of the server
	fctx, cancel := context.WithCancel(ctx)
	entries := make(chan pluginsdk.LogEntry, 10)
	done := make(chan error, 1)
	go func() {
		done <- host.FollowLog(fctx, logs.KindAnalytics, func(e pluginsdk.LogEntry) {
			select { // a slow plugin: it stops reading once entries is full
			case entries <- e:
			case <-fctx.Done():
			}
		})
	}()
	waitFor(t, func() bool { h.mu.Lock(); defer h.mu.Unlock(); return len(h.followers) == 1 })
	h.Line(logs.Key{Project: "shop", Kind: logs.KindApp, Name: "web"}, logs.Line{T: 1, L: "app"})
	h.Line(logs.Key{Project: logs.Platform, Kind: logs.KindAnalytics, Name: "x"}, logs.Line{T: 1, L: "platform"})
	h.Line(an, logs.Line{T: 2, L: "new"})
	if e := <-entries; e.Project != "shop" || e.Name != "web" || e.Line == nil || e.Line.L != "new" {
		t.Fatalf("followed: %+v", e)
	}
	// a follower that cannot keep up is told from when it missed lines
	h.mu.Lock()
	f := h.followers[0]
	h.mu.Unlock()
	for i := 0; i < 50*followBuffer; i++ {
		h.Line(an, logs.Line{T: int64(100 + i), L: "x"})
	}
	f.mu.Lock()
	missed, ok := f.missed["shop"]
	f.mu.Unlock()
	if !ok || missed.UnixNano() < 100 {
		t.Fatalf("missed: %v %v", missed, ok)
	}
	// a plugin holds a few follow calls at once, not more
	for range maxFollows - 1 {
		go host.FollowLog(fctx, logs.KindApp, func(pluginsdk.LogEntry) {})
	}
	waitFor(t, func() bool { h.mu.Lock(); defer h.mu.Unlock(); return len(h.followers) == maxFollows })
	if err := host.FollowLog(fctx, logs.KindApp, func(pluginsdk.LogEntry) {}); err == nil || !strings.Contains(err.Error(), "429") {
		t.Fatalf("one follow too many: %v", err)
	}
	cancel()
	<-done

	if err := host.AppendLog(ctx, pluginsdk.LogStream{Project: "shop", Kind: logs.KindAnalytics, Name: "import"}, []pluginsdk.LogLine{{T: t0.UnixNano(), L: "imported"}}); err != nil {
		t.Fatal(err)
	}
	if ss := ls.Streams("shop", logs.KindAnalytics); len(ss) != 2 {
		t.Fatalf("after append: %v", ss)
	}
	// a large append goes in batches, all of it
	big := make([]pluginsdk.LogLine, 3000)
	for i := range big {
		big[i] = pluginsdk.LogLine{T: t0.Add(time.Duration(i) * time.Millisecond).UnixNano(), L: strings.Repeat("y", 1000)}
	}
	imp := pluginsdk.LogStream{Project: "shop", Kind: logs.KindAnalytics, Name: "big"}
	if err := host.AppendLog(ctx, imp, big); err != nil {
		t.Fatal(err)
	}
	n := 0
	ls.Read(logs.Key{Project: "shop", Kind: logs.KindAnalytics, Name: "big"}, logs.Query{}, func(logs.Line) { n++ })
	if n != len(big) {
		t.Fatalf("appended %d of %d", n, len(big))
	}
	for _, s := range []pluginsdk.LogStream{
		{Project: "shop", Kind: logs.KindApp, Name: "web"},
		{Project: "ghost", Kind: logs.KindAnalytics, Name: "import"},
	} {
		if err := host.AppendLog(ctx, s, []pluginsdk.LogLine{{T: 1, L: "x"}}); err == nil {
			t.Errorf("appended to %+v", s)
		}
	}
	other := &pluginsdk.Host{Socket: filepath.Join(h.RunDir, "other", hostSocketName)}
	if _, err := other.LogStreams(ctx, "", ""); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("a plugin without logs:read: %v", err)
	}
}

// TestFollowerHoldsBoundedBytes: lines a follower has not taken are bounded by their size, not
// only by their number; one past the bound is missed, and taking lines frees room again.
func TestFollowerHoldsBoundedBytes(t *testing.T) {
	h := &Host{}
	f := &follower{plugin: "an", kind: logs.KindAnalytics, ch: make(chan pluginsdk.LogEntry, followBuffer), missed: map[string]time.Time{}}
	h.followers = []*follower{f}
	k := logs.Key{Project: "shop", Kind: logs.KindAnalytics, Name: "web"}
	big := strings.Repeat("x", followBytes/2+1)
	h.Line(k, logs.Line{T: 1, L: big})
	h.Line(k, logs.Line{T: 2, L: big})
	if len(f.ch) != 1 || f.held.Load() != int64(len(big)) {
		t.Fatalf("held %d lines, %d bytes", len(f.ch), f.held.Load())
	}
	if _, ok := f.missed["shop"]; !ok {
		t.Fatal("the line past the bound is not missed")
	}
	f.send(json.NewEncoder(io.Discard), <-f.ch)
	h.Line(k, logs.Line{T: 3, L: big})
	if len(f.ch) != 1 || f.held.Load() != int64(len(big)) {
		t.Fatalf("after one was taken: %d lines, %d bytes", len(f.ch), f.held.Load())
	}
}
