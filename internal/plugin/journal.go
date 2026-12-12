package plugin

import (
	"context"
	"time"

	"github.com/veksa/clowdr/internal/store"
	"github.com/veksa/clowdr/pluginsdk"
)

// What is done to the plugins goes into the store's plugin log (clowctl plugin history): who did
// it, from which version to which, and why it failed.

type actorKey struct{}

// WithActor marks what is done with ctx as done by by (an admin token); without it, by clowdrd.
func WithActor(ctx context.Context, by string) context.Context {
	return context.WithValue(ctx, actorKey{}, by)
}

func actor(ctx context.Context) string {
	if by, ok := ctx.Value(actorKey{}).(string); ok && by != "" {
		return by
	}
	return "clowdrd"
}

func (h *Host) journal(ctx context.Context, e store.PluginEvent, err error) {
	e.Time, e.By = time.Now().UTC(), actor(ctx)
	if err != nil {
		e.Error = err.Error()
	}
	if lerr := h.Store.LogPlugin(e); lerr != nil {
		h.log().Warn("plugin log", "plugin", e.Plugin, "err", lerr)
	}
}

// Install installs plugin p.Name from p.Image, or replaces the installed one, and returns its
// manifest. The plugin must start and answer within the wait, with a manifest of the same name
// that asks for no capability beyond p.Grants; otherwise the old version (if any) is started
// again and nothing is saved.
func (h *Host) Install(ctx context.Context, p store.Plugin) (pluginsdk.Manifest, error) {
	e := store.PluginEvent{Plugin: p.Name, Action: "install", Image: p.Image}
	if old, err := h.Store.Plugin(p.Name); err == nil {
		e.Action, e.From = "upgrade", old.Version
	}
	m, err := h.install(ctx, p)
	e.To = m.Version
	h.journal(ctx, e, err)
	return m, err
}

// Uninstall removes plugin name; purge removes its data volume too.
func (h *Host) Uninstall(ctx context.Context, name string, purge bool) error {
	e := store.PluginEvent{Plugin: name, Action: "remove"}
	old, err := h.Store.Plugin(name)
	if err != nil {
		return err
	}
	e.From, e.Image = old.Version, old.Image
	if purge {
		e.Action = "remove with its data"
	}
	err = h.uninstall(ctx, name, purge)
	h.journal(ctx, e, err)
	return err
}

// Restart starts the container of an installed plugin again.
func (h *Host) Restart(ctx context.Context, name string) (pluginsdk.Manifest, error) {
	old, err := h.Store.Plugin(name)
	if err != nil {
		return pluginsdk.Manifest{}, err
	}
	m, err := h.restart(ctx, name)
	h.journal(ctx, store.PluginEvent{Plugin: name, Action: "restart", Image: old.Image, From: old.Version, To: m.Version}, err)
	return m, err
}

// History is the plugin log, newest first: of plugin name, or of all when name is "".
func (h *Host) History(name string, n int) ([]store.PluginEvent, error) {
	return h.Store.PluginLog(name, n)
}
