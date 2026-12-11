package notify

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTelegramDeliverHTML(t *testing.T) {
	var mode, text string
	status := 200
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "" {
			t.Errorf("the message travels in the URL: %q", r.URL.RawQuery)
		}
		mode, text = r.FormValue("parse_mode"), r.FormValue("text")
		w.WriteHeader(status)
		w.Write([]byte(`{"ok":false,"description":"chat not found"}`))
	}))
	defer srv.Close()
	tg := &Telegram{Token: "T0KEN", ChatID: "42", API: srv.URL, ParseMode: "HTML"}
	if err := tg.Deliver(context.Background(), "<b>digest</b>"); err != nil {
		t.Fatal(err)
	}
	if mode != "HTML" || text != "<b>digest</b>" {
		t.Fatalf("parse_mode %q text %q", mode, text)
	}
	// Deliver reports a refusal, so the caller can try again later.
	status = 400
	err := tg.Deliver(context.Background(), "again")
	if err == nil || !strings.Contains(err.Error(), "chat not found") {
		t.Fatalf("refusal not reported: %v", err)
	}
	// The bot token is in the URL: a network error must not carry it.
	tg.API = "http://127.0.0.1:1"
	if err := tg.Deliver(context.Background(), "x"); err == nil || strings.Contains(err.Error(), "T0KEN") {
		t.Fatalf("network error leaks the token or is missing: %v", err)
	}
	// A token that does not make a URL must not come back in the parse error either.
	tg.Token = "T0KEN\x7f"
	if err := tg.Deliver(context.Background(), "x"); err == nil || strings.Contains(err.Error(), "T0KEN") {
		t.Fatalf("a bad token leaks or passes: %v", err)
	}
}
