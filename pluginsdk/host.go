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
	"time"
)

// Host calls clowdrd's API for this plugin, on the socket $CLOWDR_HOST. What it may call
// follows its capabilities.
type Host struct {
	// Socket is the host API's socket; "" is $CLOWDR_HOST.
	Socket string

	client *http.Client
}

// Notify sends a notification to the plugins that deliver them (CapNotifySend). Time, Source
// and Severity are filled in when empty.
func (h *Host) Notify(ctx context.Context, n Notification) error {
	return h.call(ctx, "POST", HostNotify, n, nil)
}

func (h *Host) call(ctx context.Context, method, path string, in, out any) error {
	sock := h.Socket
	if sock == "" {
		sock = os.Getenv(EnvHost)
	}
	if sock == "" {
		return errors.New(EnvHost + " is not set: clowdrd starts a plugin with it")
	}
	if h.client == nil {
		h.client = &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", sock)
			},
		}}
	}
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
	resp, err := h.client.Do(req)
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
