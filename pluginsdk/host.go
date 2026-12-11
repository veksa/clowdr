package pluginsdk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// Host calls clowdrd's API for this plugin, on the socket $CLOWDR_HOST. What it may call
// follows its capabilities.
type Host struct {
	// Socket is the host API's socket; "" is $CLOWDR_HOST.
	Socket string

	once   sync.Once
	client *http.Client
}

// Notify sends a notification to the plugins that deliver them (CapNotifySend). Time, Source
// and Severity are filled in when empty.
func (h *Host) Notify(ctx context.Context, n Notification) error {
	return h.call(ctx, "POST", HostNotify, n, nil)
}

// httpClient talks to the host API's socket. It has no overall timeout: a fetch may be long;
// the caller's context bounds it.
func (h *Host) httpClient() *http.Client {
	h.once.Do(func() {
		sock := h.Socket
		if sock == "" {
			sock = os.Getenv(EnvHost)
		}
		// a redirect in a fetched page is the site's answer, not one for this client
		h.client = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				if sock == "" {
					return nil, errors.New(EnvHost + " is not set: clowdrd starts a plugin with it")
				}
				return (&net.Dialer{}).DialContext(ctx, "unix", sock)
			},
		}}
	})
	return h.client
}

func (h *Host) call(ctx context.Context, method, path string, in, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://clowdrd"+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := h.httpClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("clowdrd %s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(b)))
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

// Fetch GETs a page of one of the server's sites through its nginx (CapSites), as a visitor
// would. The response is the site's own; an error is the host API's.
func (h *Host) Fetch(ctx context.Context, url string) (*http.Response, error) {
	b, err := json.Marshal(map[string]string{"url": url})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", "http://clowdrd"+HostFetch, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := h.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	if resp.Header.Get(HeaderFetched) == "" {
		defer resp.Body.Close()
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("clowdrd fetch %s: %s: %s", url, resp.Status, strings.TrimSpace(string(msg)))
	}
	return resp, nil
}

// HeaderFetched marks an answer of HostFetch that is the site's.
const HeaderFetched = "X-Clowdr-Fetched"
