package plugin

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/veksa/clowdr/internal/auth"
	"github.com/veksa/clowdr/pluginsdk"
)

// The host API's fetch (pluginsdk.CapSites): a plugin reads a page of one of the server's sites
// as a visitor would, through the server's own nginx, with no network of its own and no way to
// any other host.

const (
	fetchTimeout = time.Minute
	fetchMax     = 64 << 20
)

// Where nginx listens on this host; tests point them elsewhere.
func (h *Host) siteAddr(scheme string) string {
	if scheme == "https" {
		if h.SitesHTTPS != "" {
			return h.SitesHTTPS
		}
		return "127.0.0.1:443"
	}
	if h.SitesHTTP != "" {
		return h.SitesHTTP
	}
	return "127.0.0.1:80"
}

// siteDomain reports whether host is a domain a service of this server is deployed on.
func (h *Host) siteDomain(host string) bool {
	vs, err := h.Store.Services("")
	if err != nil {
		return false
	}
	for _, v := range vs {
		if auth.DomainAllowed(v.Spec.Domains, host) {
			return true
		}
	}
	return false
}

func (h *Host) serveFetch(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URL string `json:"url"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	u, err := url.Parse(req.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Port() != "" || u.Hostname() == "" {
		http.Error(w, "url must be http(s)://<domain>/<path>, with no port or credentials", http.StatusBadRequest)
		return
	}
	if !h.siteDomain(u.Hostname()) {
		http.Error(w, u.Hostname()+" is not a domain of a service on this server", http.StatusForbidden)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), fetchTimeout)
	defer cancel()
	resp, err := h.fetchSite(ctx, u)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for _, k := range []string{"Content-Type", "Content-Encoding", "Location", "Last-Modified", "Etag", "Cache-Control"} {
		if v := resp.Header.Get(k); v != "" {
			w.Header().Set(k, v)
		}
	}
	w.Header().Set(pluginsdk.HeaderFetched, "1")
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, io.LimitReader(resp.Body, fetchMax))
}

// fetchSite GETs u from nginx: over plain HTTP first, as a domain behind a proxy has no
// certificate here, then over HTTPS when nginx redirects there (the certificate is the server's
// own, so it is not checked).
func (h *Host) fetchSite(ctx context.Context, u *url.URL) (*http.Response, error) {
	plain := *u
	plain.Scheme = "http"
	resp, err := h.siteGet(ctx, &plain)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 3 {
		return resp, nil
	}
	loc, err := resp.Location()
	if err != nil || loc.Scheme != "https" || !strings.EqualFold(loc.Host, u.Host) || loc.RequestURI() != u.RequestURI() {
		return resp, nil // another redirect is the site's answer
	}
	resp.Body.Close()
	secure := *u
	secure.Scheme = "https"
	return h.siteGet(ctx, &secure)
}

func (h *Host) siteGet(ctx context.Context, u *url.URL) (*http.Response, error) {
	addr := h.siteAddr(u.Scheme)
	tr := &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
		TLSClientConfig:    &tls.Config{ServerName: u.Hostname(), InsecureSkipVerify: true},
		DisableCompression: true,
		DisableKeepAlives:  true,
	}
	c := &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "clowdrd")
	resp, err := c.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, fmt.Errorf("nginx: %w", err)
	}
	return resp, nil
}
