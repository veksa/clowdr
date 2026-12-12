// The telegram plugin delivers notifications to a Telegram chat: the server's alerts (crashes,
// failing health checks, 5xx, disk and memory, deploys and recoveries) and what other plugins
// send (docs/plugins/telegram.md).
//
//	clowctl plugin install telegram --env TELEGRAM_TOKEN=<bot token> --env TELEGRAM_CHAT_ID=<chat>
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/veksa/clowdr/pluginsdk"
	// the image is the binary alone: the roots to check api.telegram.org come with it
	_ "golang.org/x/crypto/x509roots/fallback"
)

var version = "dev"

// sender posts messages through the Bot API.
type sender struct {
	api, token, chat string
	hc               *http.Client
	data             string // where the last failure is kept
}

func main() {
	s := &sender{}
	p := &pluginsdk.Plugin{Name: "telegram", Version: version, Description: "notifications and the server's alerts to a Telegram chat",
		Deliver: func(ctx context.Context, n pluginsdk.Notification) error { return s.deliver(ctx, n) }, Egress: true,
		Status: func(ctx context.Context) []pluginsdk.Problem { return s.status(ctx) }, Memory: 16 << 20, Reserve: 8 << 20, OnDemand: true}
	if len(os.Args) == 1 { // not "manifest", which needs no settings
		var err error
		if s, err = fromEnv(os.Getenv); err != nil {
			log.Fatal(err)
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if err := p.ListenAndServe(ctx); err != nil {
		log.Fatal(err)
	}
}

func fromEnv(get func(string) string) (*sender, error) {
	s := &sender{api: get("TELEGRAM_API"), token: get("TELEGRAM_TOKEN"), chat: get("TELEGRAM_CHAT_ID"), hc: &http.Client{Timeout: 15 * time.Second}, data: pluginsdk.DataDir()}
	if s.token == "" || s.chat == "" {
		return nil, errors.New("TELEGRAM_TOKEN and TELEGRAM_CHAT_ID are required: clowctl plugin install telegram --env TELEGRAM_TOKEN=… --env TELEGRAM_CHAT_ID=…")
	}
	if s.api == "" {
		s.api = "https://api.telegram.org"
	}
	return s, nil
}

// text is the message of a notification: an icon for its severity, where it happened, and its
// title and text, with the detail (the last log lines of a crash) after a blank line.
func text(n pluginsdk.Notification) string {
	icon := map[string]string{"info": "✅", "warn": "⚠️", "error": "🔥"}[n.Severity]
	if n.Source != pluginsdk.SourceServer && n.Severity == "info" {
		icon = "📣"
	}
	where := n.Project
	if n.Service != "" {
		where += "/" + n.Service
	}
	t := icon + " " + where + ": "
	switch {
	case n.Title != "" && n.Text != "":
		t += n.Title + "\n\n" + n.Text
	case n.Title != "":
		t += n.Title
	default:
		t += n.Text
	}
	if n.Detail != "" {
		t += "\n\n" + n.Detail
	}
	return t
}

// deliver sends one notification; an error has clowdrd try again.
func (s *sender) deliver(ctx context.Context, n pluginsdk.Notification) error {
	err := s.send(ctx, text(n))
	s.record(err)
	return err
}

// failedFile keeps the last delivery that failed, until one succeeds: the plugin sleeps when idle
// and restarts with clowdrd, and platform status shows it either way.
func (s *sender) failedFile() string { return filepath.Join(s.data, "failed.json") }

type failure struct {
	At    time.Time `json:"at"`
	Error string    `json:"error"`
}

func (s *sender) record(err error) {
	if err == nil {
		os.Remove(s.failedFile())
		return
	}
	b, _ := json.Marshal(failure{At: time.Now().UTC(), Error: err.Error()})
	os.WriteFile(s.failedFile(), b, 0o600)
}

// status says when a notification last failed to reach the chat, if none got through since.
func (s *sender) status(context.Context) []pluginsdk.Problem {
	b, err := os.ReadFile(s.failedFile())
	if err != nil {
		return nil
	}
	var f failure
	if json.Unmarshal(b, &f) != nil {
		return nil
	}
	return []pluginsdk.Problem{{Text: fmt.Sprintf("a notification did not reach the Telegram chat at %s: %s", f.At.Format(time.RFC3339), f.Error)}}
}

func (s *sender) send(ctx context.Context, text string) error {
	form := url.Values{"chat_id": {s.chat}, "text": {text}, "disable_web_page_preview": {"true"}}
	req, err := http.NewRequestWithContext(ctx, "POST", s.api+"/bot"+s.token+"/sendMessage", strings.NewReader(form.Encode()))
	if err != nil {
		// a parse error quotes the URL, and the URL carries the bot token
		return errors.New("telegram: bad API URL or token")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := s.hc.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			return fmt.Errorf("telegram: %v", ue.Err)
		}
		return errors.New("telegram: request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("telegram: status %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil
}
