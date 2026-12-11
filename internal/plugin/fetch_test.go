package plugin

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/veksa/clowdr/internal/spec"
	"github.com/veksa/clowdr/internal/store"
	"github.com/veksa/clowdr/pluginsdk"
)

func TestFetchReadsOnlyTheServersSites(t *testing.T) {
	h, d, st := newHost(t)
	// nginx: plain HTTP redirects the domain with a certificate to HTTPS, serves the other
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Host == "shop.example.com":
			http.Redirect(w, r, "https://shop.example.com"+r.URL.RequestURI(), http.StatusMovedPermanently)
		case r.Host == "cdn.example.com" && r.URL.Path == "/old":
			http.Redirect(w, r, "https://cdn.example.com/new", http.StatusFound)
		default:
			io.WriteString(w, "plain "+r.Host+r.URL.Path)
		}
	}))
	defer plain.Close()
	secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		io.WriteString(w, "tls "+r.Host+r.URL.Path+" "+r.TLS.ServerName)
	}))
	defer secure.Close()
	h.SitesHTTP, h.SitesHTTPS = plain.Listener.Addr().String(), secure.Listener.Addr().String()
	for _, v := range []store.Service{
		{Project: "shop", Name: "web", Spec: spec.Service{Name: "web", Domains: []string{"shop.example.com"}}},
		{Project: "blog", Name: "cdn", Spec: spec.Service{Name: "cdn", Domains: []string{"*.example.com"}}},
	} {
		if err := st.PutService(v); err != nil {
			t.Fatal(err)
		}
	}
	d.image("sites:1", pluginsdk.Manifest{Name: "sites", Version: "1", API: pluginsdk.API, Capabilities: []string{pluginsdk.CapSites}})
	d.image("other:1", pluginsdk.Manifest{Name: "other", Version: "1", API: pluginsdk.API, Capabilities: []string{pluginsdk.CapPublic}})
	ctx := context.Background()
	for _, p := range []store.Plugin{
		{Name: "sites", Image: "sites:1", Grants: []string{pluginsdk.CapSites}, Memory: 1 << 20},
		{Name: "other", Image: "other:1", Grants: []string{pluginsdk.CapPublic}, Memory: 1 << 20},
	} {
		if _, err := h.Install(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	host := func(name string) *pluginsdk.Host {
		return &pluginsdk.Host{Socket: filepath.Join(h.RunDir, name, hostSocketName)}
	}
	get := func(name, url string) (int, string, error) {
		resp, err := host(name).Fetch(ctx, url)
		if err != nil {
			return 0, "", err
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b), nil
	}

	if code, body, err := get("sites", "https://shop.example.com/sitemap.xml"); err != nil || code != 200 || body != "tls shop.example.com/sitemap.xml shop.example.com" {
		t.Fatalf("over https: %d %q %v", code, body, err)
	}
	if code, body, err := get("sites", "https://a.example.com/x"); err != nil || code != 200 || body != "plain a.example.com/x" {
		t.Fatalf("behind a proxy: %d %q %v", code, body, err)
	}
	if code, _, err := get("sites", "https://cdn.example.com/old"); err != nil || code != http.StatusFound {
		t.Fatalf("the site's own redirect is its answer: %d %v", code, err)
	}
	for url, want := range map[string]string{
		"https://example.org/":           "not a domain of a service",
		"https://shop.example.com:8443/": "no port",
		"ftp://shop.example.com/":        "http(s)",
		"https://user@shop.example.com/": "credentials",
	} {
		if _, _, err := get("sites", url); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", url, err)
		}
	}
	if _, _, err := get("other", "https://shop.example.com/"); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("a plugin without sites:read fetched: %v", err)
	}
}
