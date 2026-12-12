package plugin

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"time"

	"github.com/veksa/clowdr/internal/logs"
	"github.com/veksa/clowdr/internal/store"
	"github.com/veksa/clowdr/pluginsdk"
)

// syncEvery is how often every plugin gets the list of projects again.
const syncEvery = time.Hour

// eventTries is how many times an event is posted before it is given up (the next sync covers
// a lost removal).
const eventTries = 3

// Sync posts the list of projects to plugin name, if it asked for project events.
func (h *Host) Sync(ctx context.Context, name string) {
	ps, err := h.Store.Projects()
	if err != nil {
		h.log().Error("plugin sync", "err", err)
		return
	}
	names := make([]string, 0, len(ps))
	for _, p := range ps {
		names = append(names, p.Name)
	}
	h.post(ctx, name, pluginsdk.Event{Kind: pluginsdk.EventProjects, Projects: names})
}

// ProjectRenamed tells the plugins that project old is now called name.
func (h *Host) ProjectRenamed(old, name string) {
	h.broadcast(pluginsdk.Event{Kind: pluginsdk.EventProjectRenamed, Project: old, To: name})
}

// ProjectRemoved tells the plugins that project is gone.
func (h *Host) ProjectRemoved(project string) {
	h.broadcast(pluginsdk.Event{Kind: pluginsdk.EventProjectRemoved, Project: project})
}

// notifyInFlight bounds the notifications on their way: a burst of them (a crash loop of many
// services) drops the excess rather than piling up goroutines.
const notifyInFlight = 32

// Notify passes a notification to the plugins that deliver them. It never blocks.
func (h *Host) Notify(n pluginsdk.Notification) {
	if n.Time.IsZero() {
		n.Time = time.Now()
	}
	if n.Severity == "" {
		n.Severity = "info"
	}
	if n.Project == "" {
		n.Project = logs.Platform
	}
	h.mu.Lock()
	if h.inFlight == nil {
		h.inFlight = make(chan struct{}, notifyInFlight)
	}
	h.mu.Unlock()
	names := slices.Collect(maps.Keys(h.runningWhere(delivers)))
	if len(names) == 0 {
		h.hold(n)
		return
	}
	for _, name := range names {
		select {
		case h.inFlight <- struct{}{}:
			go func() {
				defer func() { <-h.inFlight }()
				h.post(context.Background(), name, pluginsdk.Event{Kind: pluginsdk.EventNotify, Notify: &n})
			}()
		default:
			h.log().Warn("notification dropped: too many on their way", "plugin", name, "source", n.Source, "kind", n.Kind)
		}
	}
}

// waitingMax bounds the notifications held for a deliverer that is not up yet.
const waitingMax = 32

// hold keeps n for a plugin granted notify:deliver that is installed but not up; with none, n
// goes nowhere, and the log says so.
func (h *Host) hold(n pluginsdk.Notification) {
	ps, _ := h.Store.Plugins()
	if !slices.ContainsFunc(ps, func(p store.Plugin) bool { return slices.Contains(p.Grants, pluginsdk.CapNotifyDeliver) }) {
		h.log().Info("notification not delivered: no plugin delivers notifications", "source", n.Source, "kind", n.Kind, "project", n.Project)
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.waiting) >= waitingMax {
		h.log().Warn("notification dropped: too many wait for a plugin to deliver them", "source", n.Source, "kind", n.Kind)
		return
	}
	h.waiting = append(h.waiting, n)
}

// Deliverers are the running plugins that deliver notifications.
func (h *Host) Deliverers() []string {
	return slices.Sorted(maps.Keys(h.runningWhere(delivers)))
}

// broadcast posts project event e to the plugins that follow the projects; one that does not
// take it (down, or it did not wake) gets it when it is up again, from the store's queue.
func (h *Host) broadcast(e pluginsdk.Event) {
	names := slices.Collect(maps.Keys(h.runningWhere(nil)))
	body, _ := json.Marshal(e)
	queue := func(name string) {
		if err := h.Store.QueuePluginEvent(name, body); err != nil {
			h.log().Error("plugin: keep an event it did not take", "plugin", name, "event", e.Kind, "err", err)
		}
	}
	// one that is down is queued here, in the order of the events
	ps, _ := h.Store.Plugins()
	for _, p := range ps {
		if slices.Contains(p.Grants, pluginsdk.CapProjects) && !slices.Contains(names, p.Name) {
			queue(p.Name)
		}
	}
	for _, name := range names {
		go func() {
			if h.post(context.Background(), name, e) {
				return
			}
			if _, err := h.Store.Plugin(name); err == nil { // not a developer plugin, nor removed
				queue(name)
			}
		}()
	}
}

// drainQueue posts to plugin name what it did not take while it was down, in order, and stops
// at the first it does not take now either.
func (h *Host) drainQueue(ctx context.Context, name string) {
	bodies, done, err := h.Store.PluginEventQueue(name)
	if err != nil || len(bodies) == 0 {
		return
	}
	for i, body := range bodies {
		var e pluginsdk.Event
		if json.Unmarshal(body, &e) == nil && !h.post(ctx, name, e) {
			return
		}
		if err := done(i); err != nil {
			h.log().Error("plugin: drop a delivered event", "plugin", name, "err", err)
			return
		}
	}
	h.log().Info("plugin took the project events it missed", "plugin", name, "events", len(bodies))
}

// Run keeps the plugins in order until ctx ends: every minute it puts the idle on-demand plugins
// to sleep; every hour it moves the official plugins to clowdrd's version and tells the
// plugins that are awake about every project (Sync).
func (h *Host) Run(ctx context.Context) {
	t := time.NewTicker(syncEvery)
	defer t.Stop()
	idle := time.NewTicker(time.Minute)
	defer idle.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-idle.C:
			h.sleepIdle(ctx)
		case <-t.C:
			if ps, err := h.Store.Plugins(); err == nil {
				h.followVersion(ctx, ps)
			}
			for name := range h.runningWhere(nil) {
				if !h.asleep(name) { // it is told on waking
					h.Sync(ctx, name)
				}
			}
		}
	}
}

// post delivers e to plugin name, if it runs and asked for that kind of event, trying a few
// times. It reports whether the plugin took it; one that runs and did not ask for it did.
func (h *Host) post(ctx context.Context, name string, e pluginsdk.Event) bool {
	want := pluginsdk.CapProjects
	if e.Kind == pluginsdk.EventNotify {
		want = pluginsdk.CapNotifyDeliver
	}
	if in := h.instance(name); in == nil {
		return false
	} else if !has(in.manifest, want) {
		return true
	}
	in, done, err := h.use(ctx, name)
	if err != nil || in == nil {
		h.log().Warn("plugin did not take an event", "plugin", name, "event", e.Kind, "err", cmp.Or(err, errGone))
		return false
	}
	defer done()
	body, _ := json.Marshal(e)
	err = nil
	for try := 0; try < eventTries; try++ {
		if try > 0 {
			select {
			case <-ctx.Done():
				return false
			case <-time.After(time.Duration(try) * 2 * time.Second):
			}
		}
		if err = in.deliver(ctx, body); err == nil {
			return true
		}
	}
	h.log().Warn("plugin did not take an event", "plugin", name, "event", e.Kind, "err", err)
	return false
}

func (in *instance) deliver(ctx context.Context, body []byte) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	resp, err := in.do(ctx, pluginsdk.PathEvents, json.RawMessage(body))
	if err != nil {
		return fmt.Errorf("events: %w", err)
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	return resp.Body.Close()
}
