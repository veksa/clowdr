package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	host     = "example.com"
	key      = "0123456789abcdef"
	endpoint = "https://indexnow.example.test/indexnow"
)

var site = Site{Host: host, Key: key, Sitemap: "/sitemap.xml"}

// world serves a site and the IndexNow endpoint from one test server: every request, whatever
// its URL, is routed there with its host kept.
type world struct {
	mu       sync.Mutex
	pages    map[string]func(w http.ResponseWriter) // path on host → handler
	reply    func(w http.ResponseWriter, r *http.Request)
	posts    []submission
	notifier *Notifier
}

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{pages: map[string]func(http.ResponseWriter){}}
	w.page("/"+key+".txt", key+"\n")
	w.reply = func(rw http.ResponseWriter, _ *http.Request) { rw.WriteHeader(http.StatusAccepted) }
	srv := httptest.NewServer(http.HandlerFunc(w.serve))
	t.Cleanup(srv.Close)
	w.notifier = &Notifier{Endpoint: endpoint, HTTP: &http.Client{Transport: rewrite{srv.Listener.Addr().String()}}}
	return w
}

func (w *world) page(path, body string) {
	w.pages[path] = func(rw http.ResponseWriter) { io.WriteString(rw, body) }
}

func (w *world) serve(rw http.ResponseWriter, r *http.Request) {
	if r.Host == "indexnow.example.test" {
		var s submission
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json; charset=utf-8" || json.NewDecoder(r.Body).Decode(&s) != nil {
			rw.WriteHeader(http.StatusBadRequest)
			return
		}
		w.mu.Lock()
		w.posts = append(w.posts, s)
		w.mu.Unlock()
		w.reply(rw, r)
		return
	}
	if h := w.pages[r.URL.Path]; r.Host == host && h != nil {
		h(rw)
		return
	}
	http.NotFound(rw, r)
}

func (w *world) postCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.posts)
}

type rewrite struct{ addr string }

func (t rewrite) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Scheme != "https" {
		return nil, fmt.Errorf("not https: %s", r.URL)
	}
	r = r.Clone(r.Context())
	r.Host = r.URL.Host
	r.URL.Scheme, r.URL.Host = "http", t.addr
	return http.DefaultTransport.RoundTrip(r)
}

func urlset(locs ...string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n" + `<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">`)
	for _, l := range locs {
		fmt.Fprintf(&b, "<url><loc>%s</loc><lastmod>2026-01-02</lastmod></url>\n", l)
	}
	b.WriteString("</urlset>\n")
	return b.String()
}

func output(r Report) string {
	var b bytes.Buffer
	r.Write(&b, "blog")
	return b.String()
}

func TestNotifySitemap(t *testing.T) {
	w := newWorld(t)
	w.page("/sitemap.xml", urlset("https://example.com/", "https://example.com/a", " https://example.com/b ", "https://example.com/a",
		"https://other.example.com/x", "https://example.com:8443/y", "ftp://example.com/z"))
	r := w.notifier.Notify(context.Background(), site, nil)
	if !r.OK() {
		t.Fatalf("not ok:\n%s", output(r))
	}
	if got, want := output(r), "! blog: IndexNow left out 3 URLs on other hosts than example.com\n"+
		"→ blog: IndexNow example.com, 3 URLs from /sitemap.xml\n"+
		"✓ blog: IndexNow accepted 3 URLs (202)\n"; got != want {
		t.Fatalf("output:\n%s\nwant:\n%s", got, want)
	}
	if len(w.posts) != 1 {
		t.Fatalf("posts: %d", len(w.posts))
	}
	want := submission{Host: host, Key: key, KeyLocation: "https://example.com/" + key + ".txt",
		URLList: []string{"https://example.com/", "https://example.com/a", "https://example.com/b"}}
	if got := w.posts[0]; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("body %+v, want %+v", got, want)
	}
}

func TestNotifyBodyFieldNames(t *testing.T) {
	b, _ := json.Marshal(submission{Host: "h", Key: "k", KeyLocation: "l", URLList: []string{"u"}})
	if string(b) != `{"host":"h","key":"k","keyLocation":"l","urlList":["u"]}` {
		t.Fatal(string(b))
	}
}

func TestNotifySitemapIndex(t *testing.T) {
	w := newWorld(t)
	w.page("/sitemap.xml", `<sitemapindex><sitemap><loc>https://example.com/posts.xml</loc></sitemap>`+
		`<sitemap><loc>https://cdn.example.org/other.xml</loc></sitemap>`+
		`<sitemap><loc>https://example.com/nested.xml</loc></sitemap>`+
		`<sitemap><loc>https://example.com/missing.xml</loc></sitemap>`+
		`<sitemap><loc>https://example.com/pages.xml</loc></sitemap></sitemapindex>`)
	w.page("/posts.xml", urlset("https://example.com/p/1", "https://example.com/p/2"))
	w.page("/pages.xml", urlset("https://example.com/about", "https://example.com/p/1"))
	w.page("/nested.xml", `<sitemapindex><sitemap><loc>https://example.com/posts.xml</loc></sitemap></sitemapindex>`)
	r := w.notifier.Notify(context.Background(), site, nil)
	out := output(r)
	for _, s := range []string{"left out sitemap https://cdn.example.org/other.xml: not on example.com",
		"left out sitemap https://example.com/nested.xml: an index inside an index",
		"left out sitemap https://example.com/missing.xml: answered 404",
		"example.com, 3 URLs from /sitemap.xml", "accepted 3 URLs (202)"} {
		if !strings.Contains(out, s) {
			t.Errorf("missing %q in:\n%s", s, out)
		}
	}
	if len(w.posts) != 1 || strings.Join(w.posts[0].URLList, " ") != "https://example.com/p/1 https://example.com/p/2 https://example.com/about" {
		t.Fatalf("posts %+v", w.posts)
	}
}

// A host that only redirects to the site serves the key file from nginx, but not the sitemap:
// the warning says where it points and what to set.
func TestNotifySitemapRedirect(t *testing.T) {
	w := newWorld(t)
	w.pages["/sitemap.xml"] = func(rw http.ResponseWriter) {
		rw.Header().Set("Location", "https://www.example.com/sitemap.xml")
		rw.WriteHeader(http.StatusMovedPermanently)
	}
	r := w.notifier.Notify(context.Background(), site, nil)
	if out := output(r); r.OK() || w.postCount() != 0 || !strings.Contains(out,
		"skipped: sitemap /sitemap.xml: answered 301 Moved Permanently to https://www.example.com/sitemap.xml: submit the domain the site is served from (indexnow.host in deploy.yml)") {
		t.Fatalf("report:\n%s", out)
	}
}

func TestNotifyBatches(t *testing.T) {
	w := newWorld(t)
	locs := make([]string, 25_000)
	for i := range locs {
		locs[i] = fmt.Sprintf("https://example.com/p/%d", i)
	}
	w.page("/sitemap.xml", urlset(locs...))
	w.reply = func(rw http.ResponseWriter, _ *http.Request) { rw.WriteHeader(http.StatusOK) }
	r := w.notifier.Notify(context.Background(), site, nil)
	if !r.OK() || !strings.Contains(output(r), "accepted 25000 URLs (200)") {
		t.Fatalf("report:\n%s", output(r))
	}
	if len(w.posts) != 3 || len(w.posts[0].URLList) != 10_000 || len(w.posts[1].URLList) != 10_000 || len(w.posts[2].URLList) != 5_000 {
		t.Fatalf("%d posts", len(w.posts))
	}
	if w.posts[2].URLList[4999] != "https://example.com/p/24999" {
		t.Fatal(w.posts[2].URLList[4999])
	}
}

func TestNotifyPaths(t *testing.T) {
	w := newWorld(t) // no sitemap: paths do not need one
	r := w.notifier.Notify(context.Background(), site, []string{"/a", "/b?x=1"})
	if !r.OK() || !strings.Contains(output(r), "→ blog: IndexNow example.com, 2 URLs\n") {
		t.Fatalf("report:\n%s", output(r))
	}
	if len(w.posts) != 1 || strings.Join(w.posts[0].URLList, " ") != "https://example.com/a https://example.com/b?x=1" {
		t.Fatalf("posts %+v", w.posts)
	}
}

func TestNotifyChecksTheKeyFile(t *testing.T) {
	for name, tc := range map[string]struct {
		serve func(rw http.ResponseWriter)
		want  string
	}{
		"missing":    {nil, "answered 404"},
		"wrong body": {func(rw http.ResponseWriter) { io.WriteString(rw, "<html>not here</html>") }, "does not hold the key"},
		"redirect": {func(rw http.ResponseWriter) {
			rw.Header().Set("Location", "https://www.example.com/"+key+".txt")
			rw.WriteHeader(http.StatusMovedPermanently)
		}, "answered 301 Moved Permanently to https://www.example.com/" + key + ".txt: submit the domain the site is served from (indexnow.host"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.page("/sitemap.xml", urlset("https://example.com/"))
			w.pages["/"+key+".txt"] = tc.serve
			r := w.notifier.Notify(context.Background(), site, nil)
			out := output(r)
			if r.OK() || len(w.posts) != 0 || !strings.Contains(out, "! blog: IndexNow skipped: https://example.com/"+key+".txt: ") || !strings.Contains(out, tc.want) {
				t.Fatalf("%d posts, report:\n%s", len(w.posts), out)
			}
		})
	}
}

func TestNotifyEndpointErrors(t *testing.T) {
	for code, want := range map[int]string{
		http.StatusForbidden:           "403 Forbidden: the key is not valid",
		http.StatusUnprocessableEntity: "422 Unprocessable Entity: the URLs do not belong",
		http.StatusTooManyRequests:     "429 Too Many Requests: too many requests",
		http.StatusInternalServerError: "500 Internal Server Error (boom)",
	} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			w := newWorld(t)
			w.page("/sitemap.xml", urlset("https://example.com/"))
			w.reply = func(rw http.ResponseWriter, _ *http.Request) { http.Error(rw, "boom", code) }
			r := w.notifier.Notify(context.Background(), site, nil)
			out := output(r)
			if r.OK() || !strings.Contains(out, "! blog: IndexNow failed after 0 of 1 URLs: "+endpoint+" answered "+want) || strings.Contains(out, "✓") {
				t.Fatalf("report:\n%s", out)
			}
		})
	}
}

func TestNotifyStopsAtTheFirstFailedBatch(t *testing.T) {
	w := newWorld(t)
	locs := make([]string, 15_000)
	for i := range locs {
		locs[i] = fmt.Sprintf("https://example.com/p/%d", i)
	}
	w.page("/sitemap.xml", urlset(locs...))
	w.reply = func(rw http.ResponseWriter, _ *http.Request) {
		if len(w.posts) > 1 {
			rw.WriteHeader(http.StatusTooManyRequests)
			return
		}
		rw.WriteHeader(http.StatusAccepted)
	}
	r := w.notifier.Notify(context.Background(), site, nil)
	if r.OK() || len(w.posts) != 2 || !strings.Contains(output(r), "failed after 10000 of 15000 URLs") {
		t.Fatalf("%d posts, report:\n%s", len(w.posts), output(r))
	}
}

func TestNotifyTimeout(t *testing.T) {
	w := newWorld(t)
	w.page("/sitemap.xml", urlset("https://example.com/"))
	release := make(chan struct{})
	defer close(release)
	w.reply = func(rw http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}
	w.notifier.HTTP.Timeout = 50 * time.Millisecond
	r := w.notifier.Notify(context.Background(), site, nil)
	// the client's timeout reads "Client.Timeout exceeded", or "context deadline exceeded" when
	// the request's deadline fires first on a loaded machine
	if out := output(r); r.OK() || !strings.Contains(out, "failed after 0 of 1 URLs") || !(strings.Contains(out, "Timeout") || strings.Contains(out, "deadline exceeded")) {
		t.Fatalf("report:\n%s", out)
	}
}

// A slow sitemap uses up the read time, not the whole run: what was read before it is still
// submitted, and the sitemaps after it are left out in one line.
func TestNotifySlowSitemap(t *testing.T) {
	w := newWorld(t)
	w.page("/sitemap.xml", `<sitemapindex><sitemap><loc>https://example.com/posts.xml</loc></sitemap>`+
		`<sitemap><loc>https://example.com/slow.xml</loc></sitemap>`+
		`<sitemap><loc>https://example.com/a.xml</loc></sitemap>`+
		`<sitemap><loc>https://example.com/b.xml</loc></sitemap></sitemapindex>`)
	w.page("/posts.xml", urlset("https://example.com/p/1", "https://example.com/p/2"))
	w.page("/a.xml", urlset("https://example.com/a"))
	w.page("/b.xml", urlset("https://example.com/b"))
	release := make(chan struct{})
	defer close(release)
	w.pages["/slow.xml"] = func(rw http.ResponseWriter) {
		rw.WriteHeader(http.StatusOK)
		rw.(http.Flusher).Flush()
		<-release
	}
	w.notifier.readBudget = 200 * time.Millisecond
	w.notifier.budget = 10 * time.Second
	r := w.notifier.Notify(context.Background(), site, nil)
	out := output(r)
	if !r.OK() || w.postCount() != 1 || strings.Join(w.posts[0].URLList, " ") != "https://example.com/p/1 https://example.com/p/2" {
		t.Fatalf("%d posts, report:\n%s", w.postCount(), out)
	}
	for _, s := range []string{"left out sitemap https://example.com/slow.xml: ", "left out 2 more sitemaps: context deadline exceeded"} {
		if !strings.Contains(out, s) {
			t.Errorf("missing %q in:\n%s", s, out)
		}
	}
}

func TestNotifyCancelled(t *testing.T) {
	w := newWorld(t)
	w.page("/sitemap.xml", urlset("https://example.com/"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := w.notifier.Notify(ctx, site, nil)
	if out := output(r); r.OK() || w.postCount() != 0 || !strings.Contains(out, "context canceled") {
		t.Fatalf("report:\n%s", out)
	}
}

func TestNotifySitemapProblems(t *testing.T) {
	for name, tc := range map[string]struct{ body, want string }{
		"not xml":    {"hello", "no urlset or sitemapindex"},
		"html":       {"<html><body>hi</body></html>", "<html> is not a urlset"},
		"broken":     {"<urlset><url><loc>https://example.com/</loc>", "unexpected EOF"},
		"empty":      {"<urlset></urlset>", "no URLs of example.com"},
		"other host": {urlset("https://other.example.com/"), "no URLs of example.com in /sitemap.xml, its URLs are on other hosts (indexnow.host"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.page("/sitemap.xml", tc.body)
			r := w.notifier.Notify(context.Background(), site, nil)
			if out := output(r); r.OK() || len(w.posts) != 0 || !strings.Contains(out, tc.want) {
				t.Fatalf("report:\n%s", out)
			}
		})
	}
	w := newWorld(t)
	r := w.notifier.Notify(context.Background(), site, nil)
	if out := output(r); r.OK() || !strings.Contains(out, "skipped: sitemap /sitemap.xml: answered 404") {
		t.Fatalf("no sitemap:\n%s", out)
	}
}

func TestURLCap(t *testing.T) {
	w := newWorld(t)
	locs := make([]string, maxURLs+5)
	for i := range locs {
		locs[i] = fmt.Sprintf("https://example.com/%d", i)
	}
	// Off-host entries among the first 50,000 do not hide the cut.
	locs[0] = "https://other.example.com/0"
	w.page("/sitemap.xml", urlset(append(locs, "https://example.com/"+strings.Repeat("x", maxLoc))...))
	r := w.notifier.Notify(context.Background(), site, nil)
	out := output(r)
	for _, s := range []string{"left out 5 entries of https://example.com/sitemap.xml past its first 50000",
		"left out 1 URLs of https://example.com/sitemap.xml of 2048 characters or more", "accepted 49999 URLs"} {
		if !strings.Contains(out, s) {
			t.Errorf("missing %q in:\n%s", s, out)
		}
	}
	if !r.OK() {
		t.Fatalf("report:\n%s", out)
	}
	if n := len(w.posts); n != 5 {
		t.Fatalf("%d posts", n)
	}
}

// An index can list more than 50,000 URLs in its sitemaps; a run submits the first 50,000.
func TestURLCapAcrossAnIndex(t *testing.T) {
	w := newWorld(t)
	w.page("/sitemap.xml", `<sitemapindex><sitemap><loc>https://example.com/a.xml</loc></sitemap>`+
		`<sitemap><loc>https://example.com/b.xml</loc></sitemap><sitemap><loc>https://example.com/c.xml</loc></sitemap></sitemapindex>`)
	for _, name := range []string{"a", "b", "c"} {
		locs := make([]string, 30_000)
		for i := range locs {
			locs[i] = fmt.Sprintf("https://example.com/%s/%d", name, i)
		}
		w.page("/"+name+".xml", urlset(locs...))
	}
	r := w.notifier.Notify(context.Background(), site, nil)
	out := output(r)
	if !r.OK() || strings.Count(out, "submits the first 50000 URLs only") != 1 || !strings.Contains(out, "accepted 50000 URLs") {
		t.Fatalf("report:\n%s", out)
	}
}

// spaces is an endless stream of spaces.
type spaces struct{}

func (spaces) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = ' '
	}
	return len(p), nil
}

func TestSizeCap(t *testing.T) {
	_, err := parseSitemap(io.MultiReader(strings.NewReader("<urlset>"), spaces{}))
	if err != errTooBig {
		t.Fatalf("err = %v", err)
	}
	exact := "<urlset>" + strings.Repeat(" ", maxBytes-len("<urlset></urlset>")) + "</urlset>"
	if _, err := parseSitemap(strings.NewReader(exact)); err != nil {
		t.Fatalf("a sitemap of exactly the limit: %v", err)
	}
}

func FuzzParseSitemap(f *testing.F) {
	f.Add(urlset("https://example.com/", "https://example.com/a"))
	f.Add(`<sitemapindex><sitemap><loc>https://example.com/s.xml</loc></sitemap></sitemapindex>`)
	f.Add(`<urlset><url><loc><![CDATA[https://example.com/x]]></loc></url><foo><url/></foo></urlset>`)
	f.Add(`<?xml version="1.0"?><!DOCTYPE x><urlset/>`)
	f.Fuzz(func(t *testing.T, s string) {
		sm, err := parseSitemap(strings.NewReader(s))
		if err != nil {
			return
		}
		if len(sm.locs) > maxURLs || sm.cut > 0 && len(sm.locs) != maxURLs || sm.cut < 0 || sm.long < 0 {
			t.Fatalf("%d locs, %d cut, %d long", len(sm.locs), sm.cut, sm.long)
		}
		for _, l := range sm.locs {
			if l == "" || l != strings.TrimSpace(l) || len(l) >= maxLoc {
				t.Fatalf("loc %q", l)
			}
		}
	})
}
