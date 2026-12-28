package analytics

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/veksa/clowdr/internal/config"
)

func at(day string, hour int) time.Time { return dayTime(day).Add(time.Duration(hour) * time.Hour) }

func TestPeriods(t *testing.T) {
	for _, c := range []struct{ kind, now, from, to string }{
		{config.DigestDay, "2026-11-16", "2026-11-15", "2026-11-15"},
		{config.DigestWeek, "2026-11-16", "2026-11-09", "2026-11-15"}, // a Monday
		{config.DigestWeek, "2026-11-15", "2026-11-02", "2026-11-08"}, // a Sunday: its week is not over
		{config.DigestWeek, "2027-01-04", "2026-12-28", "2027-01-03"},
		{config.DigestMonth, "2027-01-01", "2026-12-01", "2026-12-31"},
		{config.DigestMonth, "2028-03-31", "2028-02-01", "2028-02-29"},
	} {
		s := lastPeriod(c.kind, at(c.now, 7))
		if s.from != dayTime(c.from) || s.to != dayTime(c.to) {
			t.Errorf("%s before %s: %s to %s, want %s to %s", c.kind, c.now, s.from, s.to, c.from, c.to)
		}
	}
}

// TestDigestSchedule walks through the days and looks at which digests come.
func TestDigestSchedule(t *testing.T) {
	secrets := map[string]string{SecretTelegramToken: "tok", SecretTelegramChat: "-100"}
	e := newEnv(t, at("2026-11-25", 8)) // a Wednesday
	e.configure(config.AnalyticsConf{Digest: &config.DigestConf{Every: []string{config.DigestWeek, config.DigestMonth}}}, secrets)
	ctx := context.Background()
	sent := 0
	step := func(day string, hour int, want ...string) {
		t.Helper()
		e.now = at(day, hour)
		e.m.Tick(ctx)
		e.m.Tick(ctx) // never twice
		msgs := e.tg.all()[sent:]
		sent += len(msgs)
		if len(msgs) != len(want) {
			t.Fatalf("%s %d:00: %d digests, want %v: %v", day, hour, len(msgs), want, msgs)
		}
		for i, w := range want {
			if !strings.Contains(msgs[i], w) {
				t.Errorf("%s %d:00: missing %q in %s", day, hour, w, msgs[i])
			}
		}
	}
	step("2026-11-25", 8) // turned on in the middle of a week and a month: nothing yet
	step("2026-11-30", 6) // Monday, before the hour
	step("2026-11-30", 7, "за неделю 23.11–29.11")
	step("2026-12-01", 7, "за месяц 01.11–30.11")
	step("2026-12-06", 7)
	// Telegram is down all Monday: the week comes the day after.
	e.tg.fail = errors.New("telegram is down")
	step("2026-12-07", 7)
	e.tg.fail = nil
	step("2026-12-08", 7, "за неделю 30.11–06.12")
	// Back to every day; the weeks and months stop.
	e.configure(config.AnalyticsConf{Digest: &config.DigestConf{Every: []string{config.DigestDay}}}, secrets)
	step("2026-12-14", 7, "за 13.12")
	step("2027-01-01", 7, "за 31.12")
	// All three on a Monday that is the 1st.
	e.configure(config.AnalyticsConf{Digest: &config.DigestConf{Every: config.DigestKinds}}, secrets)
	step("2027-02-01", 7, "за 31.01", "за неделю 25.01–31.01", "за месяц 01.01–31.01")
	if got := e.project().Status().Digests; got[config.DigestDay] != "2027-01-31" || got[config.DigestWeek] != "2027-01-31" || got[config.DigestMonth] != "2027-01-31" {
		t.Errorf("status %v", got)
	}
	e.configure(config.AnalyticsConf{Digest: &config.DigestConf{Off: true}}, secrets)
	step("2027-03-01", 7)
}

// TestDigestOfWeekAndMonth counts people of several days once: 30 phones come on Tuesday the 3rd,
// 24 of them come back on both the 10th and the 12th, with 6 new ones on the 12th.
func TestDigestOfWeekAndMonth(t *testing.T) {
	e := newEnv(t, at("2026-11-16", 8))
	conf := config.AnalyticsConf{Apps: testApps, Digest: &config.DigestConf{KeyEvents: []string{"item_viewed"}}}
	e.configure(conf, nil)
	var lines []string
	n := 0
	rec := func(day, i int, e, extra string) {
		n++
		lines = append(lines, fmt.Sprintf(`{"$":"analytics","v":1,"id":"r%d","ts":"2026-11-%02dT10:00:00Z","e":"%s","d":"p%d","s":"s%d-%d","app":"mobile","pf":"ios","av":"1.0.0"%s}`, n, day, e, i, day, i, extra))
	}
	come := func(day, from, to int, isNew bool) {
		for i := from; i < to; i++ {
			if isNew {
				rec(day, i, "$first_open", "")
			}
			rec(day, i, "item_viewed", "")
			rec(day, i, "$session_end", `,"p":{"duration_ms":120000}`)
		}
	}
	come(3, 0, 30, true)
	come(10, 0, 24, false)
	come(12, 0, 24, false)
	come(12, 30, 36, true)
	for i := range 5 {
		lines = append(lines, fmt.Sprintf(`{"$":"analytics","v":1,"id":"w%d","ts":"2026-11-1%dT10:00:00Z","e":"$pageview","d":"w1","s":"w%d","app":"landing","pf":"web","av":"1.0.0"}`, i, i, i))
	}
	e.feed(time.Time{}, lines...)
	p := e.project()
	p.Recompute(days(dayTime("2026-11-01"), dayTime("2026-11-15")))
	before := fmt.Sprint(p.day("2026-11-10").Active.Card(), p.day("2026-11-10").Events["item_viewed"].N)
	check := func(kind, day string, want ...string) {
		t.Helper()
		text, err := p.Digest(kind, day)
		if err != nil {
			t.Fatal(err)
		}
		t.Log("\n" + text)
		for _, w := range want {
			if !strings.Contains(text, w) {
				t.Errorf("%s: missing %q in\n%s", kind, w, text)
			}
		}
	}
	check(config.DigestWeek, "2026-11-12",
		"Аналитика shop за неделю 09.11–15.11",
		"Активные: <code>WAU 30</code> · <code>MAU 36</code> · DAU в среднем 11 · прошлая неделя 30 (+0%)",
		"Удержание W1 когорты 02.11–08.11: <code>80%</code> (из 30)",
		"item_viewed <code>54</code> (30 чел.)",
		"в среднем <code>2 мин</code>",
		"Версии: <code>iOS 1.0.0 100%</code>",
		"Сайт: посетители <code>1</code> (новые 1)")
	check(config.DigestMonth, "2026-11-12",
		"Аналитика shop за месяц 01.11–30.11",
		"Активные: <code>MAU 36</code> · DAU в среднем",
		"item_viewed <code>84</code> (36 чел.)")
	// The days themselves stay as they were: the cache is shared.
	if after := fmt.Sprint(p.day("2026-11-10").Active.Card(), p.day("2026-11-10").Events["item_viewed"].N); after != before {
		t.Errorf("the rollup of a day changed: %s, was %s", after, before)
	}
	if _, err := p.Digest("year", "2026-11-12"); err == nil {
		t.Error("a period nobody knows")
	}
}
