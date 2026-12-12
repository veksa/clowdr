// The telegram plugin delivers notifications to a Telegram chat: the server's alerts (crashes,
// failing health checks, 5xx, disk and memory, deploys and recoveries) and what other plugins
// send (docs/plugins/telegram.md).
//
//	clowctl plugin install telegram --env TELEGRAM_TOKEN=<bot token> --env TELEGRAM_CHAT_ID=<chat>
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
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
}

func main() {
	s := &sender{}
	p := &pluginsdk.Plugin{Name: "telegram", Version: version, Description: "notifications and the server's alerts to a Telegram chat",
		Deliver: func(ctx context.Context, n pluginsdk.Notification) error { return s.deliver(ctx, n) }, Egress: true, Memory: 16 << 20, Reserve: 8 << 20, OnDemand: true}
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
	s := &sender{api: get("TELEGRAM_API"), token: get("TELEGRAM_TOKEN"), chat: get("TELEGRAM_CHAT_ID"), hc: &http.Client{Timeout: 15 * time.Second}}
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
	return s.send(ctx, text(n))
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
