package analytics

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/veksa/clowdr/pluginsdk"
)

// TestPluginKnowsTheProjectsAfterARename: a renamed project exists under its new name at once,
// a removed one no more, without waiting for the next list of the projects; before the first
// list every project is taken to exist.
func TestPluginKnowsTheProjectsAfterARename(t *testing.T) {
	m := &Manager{Dir: t.TempDir(), Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	defer m.Close()
	p := Plugin(m, "test")
	ctx := context.Background()
	if !m.Exists("anything") {
		t.Fatal("before the first list")
	}
	p.Events(ctx, pluginsdk.Event{Kind: pluginsdk.EventProjects, Projects: []string{"shop", "blog"}})
	p.Events(ctx, pluginsdk.Event{Kind: pluginsdk.EventProjectRenamed, Project: "shop", To: "store"})
	p.Events(ctx, pluginsdk.Event{Kind: pluginsdk.EventProjectRemoved, Project: "blog"})
	if m.Exists("shop") || !m.Exists("store") || m.Exists("blog") {
		t.Fatalf("shop %v store %v blog %v", m.Exists("shop"), m.Exists("store"), m.Exists("blog"))
	}
}
