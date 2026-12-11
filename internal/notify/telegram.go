// Package notify sends Telegram messages for analytics (digests, installs). The server's alerts
// go through the official telegram plugin (plugins/telegram).
package notify

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type Telegram struct {
	Token  string
	ChatID string
	// API is the Bot API base URL (default https://api.telegram.org).
	API string
	// ParseMode is Telegram's parse_mode ("HTML"); empty sends plain text.
	ParseMode string
	Log       *slog.Logger

	hc http.Client
}

// Deliver posts text and waits for Telegram's answer, so the caller can retry a failure.
func (t *Telegram) Deliver(ctx context.Context, text string) error { return t.post(ctx, text) }

func (t *Telegram) post(ctx context.Context, text string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	api := t.API
	if api == "" {
		api = "https://api.telegram.org"
	}
	form := url.Values{"chat_id": {t.ChatID}, "text": {text}, "disable_web_page_preview": {"true"}}
	if t.ParseMode != "" {
		form.Set("parse_mode", t.ParseMode)
	}
	// The text goes in the body: a digest in Cyrillic is kilobytes once URL-encoded, more than a
	// request line should carry.
	req, err := http.NewRequestWithContext(ctx, "POST", api+"/bot"+t.Token+"/sendMessage", strings.NewReader(form.Encode()))
	if err != nil {
		// A parse error quotes the URL, and the URL carries the bot token.
		return fmt.Errorf("telegram: bad API URL or token")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := t.hc.Do(req)
	if err != nil {
		// The URL carries the bot token: keep it out of the error.
		if ue, ok := err.(*url.Error); ok {
			return fmt.Errorf("telegram: %v", ue.Err)
		}
		return fmt.Errorf("telegram: request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("telegram: status %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil
}
