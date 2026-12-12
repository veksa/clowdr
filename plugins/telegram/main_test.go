package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/veksa/clowdr/internal/notify"
	"github.com/veksa/clowdr/pluginsdk"
)

func TestAlertReachesTheChat(t *testing.T) {
	var got []string
	tg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/botT0K/sendMessage" || r.FormValue("chat_id") != "42" {
			http.Error(w, `{"ok":false}`, 400)
			return
		}
		got = append(got, r.FormValue("text"))
	}))
	defer tg.Close()
	s, err := fromEnv(env{"TELEGRAM_API": tg.URL, "TELEGRAM_TOKEN": "T0K", "TELEGRAM_CHAT_ID": "42"}.get)
	if err != nil {
		t.Fatal(err)
	}
	s.data = t.TempDir()
	h := (&pluginsdk.Plugin{Name: "telegram", Deliver: s.deliver, Egress: true}).Handler()
	post := func(body string) int {
		r := httptest.NewRequest("POST", pluginsdk.PathEvents, strings.NewReader(body))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	if c := post(`{"kind":"notify","notify":{"project":"shop","service":"api","source":"clowdrd","kind":"crash","severity":"error","text":"exited with 1","detail":"panic: boom"}}`); c != 204 {
		t.Fatal(c)
	}
	if c := post(`{"kind":"projects","projects":["shop"]}`); c != 204 {
		t.Fatal("project events are not for this plugin", c)
	}
	if c := post(`{"kind":"notify","notify":{"project":"shop","source":"reports","kind":"digest","severity":"info","title":"Daily report","text":"12 signups"}}`); c != 204 {
		t.Fatal(c)
	}
	if len(got) != 2 || got[0] != "🔥 shop/api: exited with 1\n\npanic: boom" || got[1] != "📣 shop: Daily report\n\n12 signups" {
		t.Fatalf("%q", got)
	}
	s.tg.ChatID = "7" // telegram refuses: clowdrd tries again
	if ps := s.status(context.Background()); ps != nil {
		t.Fatalf("problems before a failure: %v", ps)
	}
	if c := post(`{"kind":"notify","notify":{"project":"_platform","source":"clowdrd","kind":"disk","severity":"warn","text":"disk 91% full"}}`); c != 500 {
		t.Fatal(c)
	}
	// platform status says so until a notification gets through
	if ps := s.status(context.Background()); len(ps) != 1 || !strings.Contains(ps[0].Text, "did not reach the Telegram chat") || strings.Contains(ps[0].Text, "T0K") {
		t.Fatalf("problems after a failure: %v", ps)
	}
	s.tg.ChatID = "42"
	if c := post(`{"kind":"notify","notify":{"project":"shop","source":"reports","kind":"digest","severity":"info","text":"back"}}`); c != 204 {
		t.Fatal(c)
	}
	if ps := s.status(context.Background()); ps != nil {
		t.Fatalf("problems after a delivery: %v", ps)
	}
	m := (&pluginsdk.Plugin{Name: "telegram", Deliver: s.deliver, Egress: true}).Manifest()
	if strings.Join(m.Capabilities, ",") != "notify:deliver,net:egress" {
		t.Fatal(m.Capabilities)
	}
}

func TestNeedsTokenAndChat(t *testing.T) {
	if _, err := fromEnv(env{"TELEGRAM_TOKEN": "x"}.get); err == nil {
		t.Fatal("started without a chat")
	}
	if err := (&notify.Telegram{API: "http://[::1", Token: "secret", ChatID: "1"}).Deliver(context.Background(), "x"); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatal("the token leaked into an error:", err)
	}
}

type env map[string]string

func (e env) get(k string) string { return e[k] }
