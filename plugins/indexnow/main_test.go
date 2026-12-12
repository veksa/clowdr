package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/veksa/clowdr/pluginsdk"
)

func service(cfg string, domains ...string) pluginsdk.Service {
	return pluginsdk.Service{Project: "shop", Name: "web", Domains: domains, Config: json.RawMessage(cfg)}
}

func TestResolve(t *testing.T) {
	st, ok, err := resolve(service(`{"key":"0123456789abcdef"}`, "*.example.com", "example.com", "www.example.com"))
	if err != nil || !ok || st != (Site{Host: "example.com", Key: "0123456789abcdef", Sitemap: "/sitemap.xml"}) {
		t.Fatalf("%+v %v %v", st, ok, err)
	}
	st, _, _ = resolve(service(`{"key":"docs-key-1","host":"help.example.com","sitemap":"/sitemap-index.xml"}`, "docs.example.com", "help.example.com"))
	if st != (Site{Host: "help.example.com", Key: "docs-key-1", Sitemap: "/sitemap-index.xml"}) {
		t.Fatalf("%+v", st)
	}
	if _, ok, err := resolve(service(`{"key":"abcdefgh"}`)); ok || err != nil {
		t.Fatalf("no domains: %v %v", ok, err)
	}
	for name, cfg := range map[string]string{
		"bad key":       `{"key":"abc\"; return 200"}`,
		"short key":     `{"key":"abc"}`,
		"host off":      `{"key":"abcdefgh","host":"b.com"}`,
		"bad sitemap":   `{"key":"abcdefgh","sitemap":"sitemap.xml"}`,
		"not an object": `[1]`,
	} {
		if _, _, err := resolve(service(cfg, "a.com")); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if _, _, err := resolve(service(`{"key":"abcdefgh"}`, "*.a.com")); err == nil {
		t.Error("only wildcards: no error")
	}
	_, _, err = resolve(service(`{}`, "a.com"))
	if err == nil || !regexp.MustCompile(`key is required, for example [0-9a-f]{32} `).MatchString(err.Error()) {
		t.Fatalf("a missing key should suggest one: %v", err)
	}
}

func TestHooks(t *testing.T) {
	w := newWorld(t)
	w.page("/sitemap.xml", urlset("https://example.com/", "https://example.com/a"))
	p := &plugin{keys: loadKeys(filepath.Join(t.TempDir(), "keys.json")), notifier: w.notifier}
	ctx := context.Background()
	s := service(`{"key":"`+key+`"}`, host)

	got, err := p.prepare(ctx, s)
	if err != nil || len(got.Routes) != 1 || got.Routes[0] != (pluginsdk.HookRoute{Path: "/" + key + ".txt", Exact: true}) {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := p.prepare(ctx, service(`{"key":"x"}`, host)); err == nil {
		t.Fatal("prepare took a bad key")
	}

	// the key file, on the project's domains only, for keys its deploys named
	serve := func(project, path string) int {
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set(pluginsdk.HeaderProject, project)
		rec := httptest.NewRecorder()
		p.keys.serveKey(rec, r)
		if rec.Code == 200 && rec.Body.String() != key+"\n" {
			t.Fatalf("body %q", rec.Body.String())
		}
		return rec.Code
	}
	if serve("shop", "/"+key+".txt") != 200 || serve("blog", "/"+key+".txt") != 404 || serve("", "/"+key+".txt") != 404 || serve("shop", "/fedcba9876543210.txt") != 404 {
		t.Fatal("key file served where it should not be, or not where it should")
	}
	// the keys survive a restart, and go with the project
	p.keys = loadKeys(p.keys.path)
	if serve("shop", "/"+key+".txt") != 200 {
		t.Fatal("key lost on restart")
	}
	p.keys.event(ctx, pluginsdk.Event{Kind: pluginsdk.EventProjectRenamed, Project: "shop", To: "store"})
	if serve("shop", "/"+key+".txt") != 404 || serve("store", "/"+key+".txt") != 200 {
		t.Fatal("rename")
	}
	p.keys.event(ctx, pluginsdk.Event{Kind: pluginsdk.EventProjects, Projects: []string{"blog"}})
	if serve("store", "/"+key+".txt") != 404 {
		t.Fatal("a gone project keeps its key")
	}

	var out bytes.Buffer
	if err := p.live(ctx, pluginsdk.Release{Service: s, ID: 4}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "✓ web: IndexNow accepted 2 URLs (202)") || w.postCount() != 1 {
		t.Fatalf("live:\n%s", out.String())
	}

	// clowctl indexnow [service] [path…]
	var stdout, stderr bytes.Buffer
	call := pluginsdk.CLICall{Project: "shop", Args: []string{"/posts/new"}, Services: []pluginsdk.Service{s}}
	if code := p.cli(ctx, call, &stdout, &stderr); code != 0 || !strings.Contains(stderr.String(), "accepted 1 URLs") {
		t.Fatalf("%d %s", code, stderr.String())
	}
	if w.posts[1].URLList[0] != "https://example.com/posts/new" {
		t.Fatalf("%+v", w.posts[1])
	}
	stderr.Reset()
	call.Args = []string{"api"}
	if code := p.cli(ctx, call, &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), "service api of shop is not deployed with a plugins.indexnow block") {
		t.Fatalf("%d %s", code, stderr.String())
	}
	w.reply = func(rw http.ResponseWriter, _ *http.Request) { rw.WriteHeader(http.StatusTooManyRequests) }
	call.Args = nil
	if code := p.cli(ctx, call, &stdout, &stderr); code != 1 {
		t.Fatalf("a refused submission exits with %d", code)
	}
}

func TestLoadKeysStartsOverFromACorruptFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.json")
	os.WriteFile(path, []byte("{not json"), 0o600)
	k := loadKeys(path)
	if err := k.add("shop", "abcdefgh"); err != nil {
		t.Fatal(err)
	}
	if got := loadKeys(path).m["shop"]; len(got) != 1 || got[0] != "abcdefgh" {
		t.Fatalf("%v", got)
	}
}
