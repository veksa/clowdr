package plugin

import (
	"context"
	"testing"
	"time"

	"github.com/veksa/clowdr/internal/store"
	"github.com/veksa/clowdr/pluginsdk"
)

// TestProblemsOfThePlugins asks the running plugins what is wrong with them, keeps what a
// plugin said before it went to sleep, and leaves out the plugins that never say.
func TestProblemsOfThePlugins(t *testing.T) {
	h, d, _ := newHost(t)
	ctx := context.Background()
	rep := d.image("rep:1", pluginsdk.Manifest{Name: "rep", Version: "1", API: pluginsdk.API, Capabilities: []string{pluginsdk.CapPublic}, Status: true, OnDemand: true})
	rep.problems = []pluginsdk.Problem{{Project: "shop", Text: "no mail server set"}, {Text: "a report failed"}}
	d.image("quiet:1", pluginsdk.Manifest{Name: "quiet", Version: "1", API: pluginsdk.API, Capabilities: []string{pluginsdk.CapPublic}})
	for _, p := range []store.Plugin{{Name: "rep", Image: "rep:1"}, {Name: "quiet", Image: "quiet:1"}} {
		p.Grants, p.Memory = []string{pluginsdk.CapPublic}, 1<<20
		if _, err := h.Install(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	text := func(ps []Problem) (out []string) {
		for _, p := range ps {
			out = append(out, p.Plugin+"/"+p.Project+": "+p.Text)
		}
		return out
	}
	want := "[rep/: a report failed rep/shop: no mail server set]"
	if got := text(h.Problems(ctx)); fmtList(got) != want {
		t.Fatalf("problems %v", got)
	}

	// asleep, it says what it said before
	in := h.instance("rep")
	in.mu.Lock()
	in.used = time.Now().Add(-2 * idleAfter)
	in.mu.Unlock()
	h.sleepIdle(ctx)
	if !h.asleep("rep") {
		t.Fatal("did not sleep")
	}
	rep.mu.Lock()
	rep.problems = nil // what it would say now, if it were asked
	rep.mu.Unlock()
	if got := text(h.Problems(ctx)); fmtList(got) != want {
		t.Fatalf("while asleep %v", got)
	}
}

func fmtList(s []string) string {
	out := "["
	for i, v := range s {
		if i > 0 {
			out += " "
		}
		out += v
	}
	return out + "]"
}
