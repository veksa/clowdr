// The submission to IndexNow (https://www.indexnow.org) of which pages of a site changed: the
// URLs of its sitemap after a deploy, or the pages given by hand. IndexNow is read by Bing,
// Yandex, Seznam and Naver; Google does not use it. A submission is a hint to search engines,
// so nothing here fails the caller: every problem ends up in the Report.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Endpoint is the shared IndexNow endpoint: it passes every submission on to all search engines
// that take part.
const Endpoint = "https://api.indexnow.org/indexnow"

// Limits of one run. A sitemap holds at most 50,000 URLs and 50 MB (sitemaps.org), a run submits
// at most 50,000 URLs in all, and one POST takes at most 10,000 URLs (indexnow.org).
const (
	maxURLs    = 50_000
	maxLoc     = 2048 // a sitemap URL is shorter than 2,048 characters (sitemaps.org)
	maxBytes   = 50 << 20
	batchSize  = 10_000
	budget     = 30 * time.Second
	readBudget = 20 * time.Second // of budget: the key file and the sitemaps, so a slow sitemap leaves time to submit
	maxKeyFile = 1 << 10
	maxReply   = 1 << 10
)

// Site is where to submit: the host, its key, and the path of its sitemap.
type Site struct {
	Host    string
	Key     string
	Sitemap string
}

// Notifier submits URLs to IndexNow.
type Notifier struct {
	// HTTP sends the requests; nil uses http.DefaultTransport. Redirects are never followed:
	// IndexNow does not follow a key file's redirect, and a sitemap must sit where it is named.
	HTTP *http.Client
	// Endpoint receives the submissions; "" is Endpoint.
	Endpoint string

	// budget and readBudget replace the package's in tests; zero is the package's.
	budget, readBudget time.Duration
}

// Report is what a Notify did, in the order it happened.
type Report struct {
	lines      []line
	urls       int    // URLs submitted
	accepted   int    // URLs the endpoint accepted
	lastStatus string // status code of the last accepted batch
}

type line struct {
	warn bool
	text string
}

func (r *Report) info(format string, a ...any) {
	r.lines = append(r.lines, line{text: fmt.Sprintf(format, a...)})
}

func (r *Report) warn(format string, a ...any) {
	r.lines = append(r.lines, line{warn: true, text: fmt.Sprintf(format, a...)})
}

// Write prints the report, a line per step: "→" for progress, "✓" when every URL was accepted,
// "!" for a warning.
func (r Report) Write(w io.Writer, service string) {
	for _, l := range r.lines {
		mark := "→"
		if l.warn {
			mark = "!"
		}
		fmt.Fprintf(w, "%s %s: IndexNow %s\n", mark, service, l.text)
	}
	if r.OK() {
		fmt.Fprintf(w, "✓ %s: IndexNow accepted %d URLs (%s)\n", service, r.accepted, r.lastStatus)
	}
}

// OK reports whether every URL was submitted and accepted.
func (r Report) OK() bool { return r.urls > 0 && r.accepted == r.urls }

// Notify submits the given paths of s.Host, or, with none, every URL of the sitemap at s.Sitemap.
// It first checks that https://<host>/<key>.txt holds the key, as IndexNow will, and skips the
// submission when it does not. The whole run takes at most 30 seconds and is not retried; reading
// the key file and the sitemaps stops after 20 of them, so that what was read is still submitted.
func (n *Notifier) Notify(ctx context.Context, s Site, paths []string) Report {
	ctx, cancel := context.WithTimeout(ctx, or(n.budget, budget))
	defer cancel()
	readCtx, cancelRead := context.WithTimeout(ctx, or(n.readBudget, readBudget))
	defer cancelRead()
	var r Report
	c := n.client()
	keyURL := "https://" + s.Host + "/" + s.Key + ".txt"
	if err := checkKeyFile(readCtx, c, keyURL, s.Key); err != nil {
		r.warn("skipped: %s: %v", keyURL, err)
		return r
	}
	var urls []string
	if len(paths) > 0 {
		for _, p := range paths {
			urls = append(urls, "https://"+s.Host+p)
		}
		r.info("%s, %d URLs", s.Host, len(urls))
	} else {
		var off int
		var err error
		urls, off, err = collect(readCtx, c, s.Host, s.Sitemap, &r)
		if err != nil {
			r.warn("skipped: sitemap %s: %v", s.Sitemap, err)
			return r
		}
		if off > 0 {
			r.warn("left out %d URLs on other hosts than %s", off, s.Host)
		}
		if len(urls) == 0 && off > 0 {
			r.warn("skipped: no URLs of %s in %s, its URLs are on other hosts (indexnow.host in deploy.yml)", s.Host, s.Sitemap)
			return r
		}
		if len(urls) == 0 {
			r.warn("skipped: no URLs of %s in %s", s.Host, s.Sitemap)
			return r
		}
		r.info("%s, %d URLs from %s", s.Host, len(urls), s.Sitemap)
	}
	r.urls = len(urls)
	endpoint := n.Endpoint
	if endpoint == "" {
		endpoint = Endpoint
	}
	for start := 0; start < len(urls); start += batchSize {
		batch := urls[start:min(start+batchSize, len(urls))]
		code, err := submit(ctx, c, endpoint, submission{Host: s.Host, Key: s.Key, KeyLocation: keyURL, URLList: batch})
		if err != nil {
			r.warn("failed after %d of %d URLs: %v", r.accepted, len(urls), err)
			return r
		}
		r.accepted += len(batch)
		r.lastStatus = code
	}
	return r
}

func or(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

func (n *Notifier) client() *http.Client {
	c := &http.Client{}
	if n.HTTP != nil {
		*c = *n.HTTP
	}
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return c
}

// checkKeyFile fetches the key file the way IndexNow does: no redirects, 200, the key as the body.
func checkKeyFile(ctx context.Context, c *http.Client, keyURL, key string) error {
	resp, err := get(ctx, c, keyURL)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if redirect(resp) {
		return errors.New(answered(resp))
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("answered %s, want 200 with the key (the indexnow plugin serves it on the service's domains)", resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxKeyFile))
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(b)) != key {
		return errors.New("does not hold the key from deploy.yml")
	}
	return nil
}

func redirect(resp *http.Response) bool {
	return resp.StatusCode/100 == 3 && resp.Header.Get("Location") != ""
}

// answered describes a response other than 200. A redirect is not followed, as IndexNow does
// not follow one either; it usually means the host is a domain that only redirects to the site.
func answered(resp *http.Response) string {
	if !redirect(resp) {
		return "answered " + resp.Status
	}
	return fmt.Sprintf("answered %s to %s: submit the domain the site is served from (indexnow.host in deploy.yml)",
		resp.Status, firstLine(resp.Header.Get("Location")))
}

func get(ctx context.Context, c *http.Client, u string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	return c.Do(req)
}

// collect reads the sitemap and, when it is an index, the sitemaps it lists on the same host,
// one level deep. It returns the URLs on host, without repeats, and how many it left out as
// being on another host.
func collect(ctx context.Context, c *http.Client, host, sitemap string, r *Report) (urls []string, offHost int, err error) {
	seen := map[string]bool{}
	full := false
	add := func(sm sitemapFile) {
		for _, loc := range sm.locs {
			if !onHost(loc, host) {
				offHost++
				continue
			}
			if seen[loc] {
				continue
			}
			if len(urls) == maxURLs {
				full = true
				r.warn("submits the first %d URLs only", maxURLs)
				return
			}
			seen[loc] = true
			urls = append(urls, loc)
		}
	}
	top := "https://" + host + sitemap
	sm, err := fetchSitemap(ctx, c, top)
	if err != nil {
		return nil, 0, err
	}
	sm.warnLimits(top, r)
	if !sm.index {
		add(sm)
		return urls, offHost, nil
	}
	for i, child := range sm.locs {
		if full {
			break
		}
		if ctx.Err() != nil {
			// Out of read time: one line for the rest, and what was read is still submitted.
			r.warn("left out %d more sitemaps: %v", len(sm.locs)-i, ctx.Err())
			break
		}
		if !onHost(child, host) {
			r.warn("left out sitemap %s: not on %s", child, host)
			continue
		}
		nested, err := fetchSitemap(ctx, c, child)
		switch {
		case err != nil:
			r.warn("left out sitemap %s: %v", child, err)
		case nested.index:
			r.warn("left out sitemap %s: an index inside an index", child)
		default:
			nested.warnLimits(child, r)
			add(nested)
		}
	}
	return urls, offHost, nil
}

func fetchSitemap(ctx context.Context, c *http.Client, u string) (sitemapFile, error) {
	resp, err := get(ctx, c, u)
	if err != nil {
		return sitemapFile{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return sitemapFile{}, errors.New(answered(resp))
	}
	return parseSitemap(resp.Body)
}

var errTooBig = fmt.Errorf("larger than %d MB", maxBytes>>20)

// sitemapFile is one parsed sitemap: the <loc> of each entry, and what the limits of
// sitemaps.org left out of them.
type sitemapFile struct {
	index bool     // a <sitemapindex>: locs are sitemaps
	locs  []string // at most maxURLs
	cut   int      // entries past the first maxURLs
	long  int      // locs of maxLoc characters or more
}

// warnLimits reports what the limits left out of the sitemap at u, so that a cut list is never
// silent.
func (sm sitemapFile) warnLimits(u string, r *Report) {
	if sm.cut > 0 {
		r.warn("left out %d entries of %s past its first %d", sm.cut, u, maxURLs)
	}
	if sm.long > 0 {
		r.warn("left out %d URLs of %s of %d characters or more", sm.long, u, maxLoc)
	}
}

// parseSitemap reads a <urlset> or a <sitemapindex> from at most maxBytes of XML.
func parseSitemap(rd io.Reader) (sitemapFile, error) {
	dec := xml.NewDecoder(&capReader{r: rd, left: maxBytes})
	var sm sitemapFile
	root := ""
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			if root == "" {
				return sitemapFile{}, errors.New("no urlset or sitemapindex")
			}
			return sm, nil
		}
		if err != nil {
			return sitemapFile{}, err
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		if root == "" {
			root = se.Name.Local
			switch root {
			case "urlset":
			case "sitemapindex":
				sm.index = true
			default:
				return sitemapFile{}, fmt.Errorf("<%s> is not a urlset or a sitemapindex", root)
			}
			continue
		}
		want := "url"
		if sm.index {
			want = "sitemap"
		}
		if se.Name.Local != want {
			if err := dec.Skip(); err != nil {
				return sitemapFile{}, err
			}
			continue
		}
		var entry struct {
			Loc string `xml:"loc"`
		}
		if err := dec.DecodeElement(&entry, &se); err != nil {
			return sitemapFile{}, err
		}
		switch loc := strings.TrimSpace(entry.Loc); {
		case loc == "":
		case len(loc) >= maxLoc:
			sm.long++
		case len(sm.locs) == maxURLs:
			sm.cut++
		default:
			sm.locs = append(sm.locs, loc)
		}
	}
}

// capReader fails once more than left bytes were read, so an oversized sitemap is an error and
// not a silently cut list.
type capReader struct {
	r    io.Reader
	left int64
}

func (c *capReader) Read(p []byte) (int, error) {
	if c.left < 0 {
		return 0, errTooBig
	}
	if int64(len(p)) > c.left+1 {
		p = p[:c.left+1]
	}
	n, err := c.r.Read(p)
	c.left -= int64(n)
	if c.left < 0 {
		return 0, errTooBig
	}
	return n, err
}

// onHost reports whether loc is an http(s) URL of host, without a port or credentials.
func onHost(loc, host string) bool {
	u, err := url.Parse(loc)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.User == nil && strings.EqualFold(u.Host, host)
}

type submission struct {
	Host        string   `json:"host"`
	Key         string   `json:"key"`
	KeyLocation string   `json:"keyLocation"`
	URLList     []string `json:"urlList"`
}

// submit posts one batch; 200 and 202 mean it was accepted.
func submit(ctx context.Context, c *http.Client, endpoint string, s submission) (string, error) {
	body, err := json.Marshal(s)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	resp, err := c.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusAccepted {
		return fmt.Sprint(resp.StatusCode), nil
	}
	reply, _ := io.ReadAll(io.LimitReader(resp.Body, maxReply))
	msg := fmt.Sprintf("%s answered %s", endpoint, resp.Status)
	if hint := statusHints[resp.StatusCode]; hint != "" {
		msg += ": " + hint
	}
	if s := strings.TrimSpace(string(reply)); s != "" {
		msg += " (" + firstLine(s) + ")"
	}
	return "", errors.New(msg)
}

// statusHints are the meanings indexnow.org gives its error codes.
var statusHints = map[int]string{
	http.StatusBadRequest:          "invalid format",
	http.StatusForbidden:           "the key is not valid or its file does not match",
	http.StatusUnprocessableEntity: "the URLs do not belong to the host, or the key does not match the protocol",
	http.StatusTooManyRequests:     "too many requests, try again later",
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(s, "\n")
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}
