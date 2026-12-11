// The telegram plugin sends the server's alerts to a Telegram chat: crashes, failing health
// checks, 5xx, disk and memory, deploys and recoveries (docs/plugins/telegram.md).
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
	s, err := fromEnv(os.Getenv)
	if err != nil {
		log.Fatal(err)
	}
	p := &pluginsdk.Plugin{Name: "telegram", Version: version, Description: "the server's alerts to a Telegram chat",
		Alerts: s.alert, Egress: true}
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

// text is the message of an alert: an icon for its severity, where it happened, what happened,
// and the detail (the last log lines of a crash) after a blank line.
func text(a pluginsdk.Alert) string {
	icon := map[string]string{"info": "✅", "warn": "⚠️", "error": "🔥"}[a.Severity]
	where := a.Project
	if a.Service != "" {
		where += "/" + a.Service
	}
	t := fmt.Sprintf("%s %s: %s", icon, where, a.Message)
	if a.Detail != "" {
		t += "\n\n" + a.Detail
	}
	return t
}

// alert sends one alert; an error has clowdrd try again.
func (s *sender) alert(ctx context.Context, a pluginsdk.Alert) error {
	return s.send(ctx, text(a))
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
