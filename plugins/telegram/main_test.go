package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
	h := (&pluginsdk.Plugin{Name: "telegram", Alerts: s.alert, Egress: true}).Handler()
	post := func(body string) int {
		r := httptest.NewRequest("POST", pluginsdk.PathEvents, strings.NewReader(body))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	if c := post(`{"kind":"alert","alert":{"project":"shop","service":"api","kind":"crash","severity":"error","message":"exited with 1","detail":"panic: boom"}}`); c != 204 {
		t.Fatal(c)
	}
	if c := post(`{"kind":"projects","projects":["shop"]}`); c != 204 {
		t.Fatal("project events are not for this plugin", c)
	}
	if len(got) != 1 || got[0] != "🔥 shop/api: exited with 1\n\npanic: boom" {
		t.Fatalf("%q", got)
	}
	s.chat = "7" // telegram refuses: clowdrd tries again
	if c := post(`{"kind":"alert","alert":{"project":"_platform","kind":"disk","severity":"warn","message":"disk 91% full"}}`); c != 500 {
		t.Fatal(c)
	}
	m := (&pluginsdk.Plugin{Name: "telegram", Alerts: s.alert, Egress: true}).Manifest()
	if strings.Join(m.Capabilities, ",") != "events:alerts,net:egress" {
		t.Fatal(m.Capabilities)
	}
}

func TestNeedsTokenAndChat(t *testing.T) {
	if _, err := fromEnv(env{"TELEGRAM_TOKEN": "x"}.get); err == nil {
		t.Fatal("started without a chat")
	}
	if err := (&sender{api: "http://[::1", token: "secret", chat: "1", hc: http.DefaultClient}).send(context.Background(), "x"); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatal("the token leaked into an error:", err)
	}
}

type env map[string]string

func (e env) get(k string) string { return e[k] }
