package plugin

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"time"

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
		n.Project = "_platform"
	}
	h.mu.Lock()
	if h.inFlight == nil {
		h.inFlight = make(chan struct{}, notifyInFlight)
	}
	var names []string
	for name, in := range h.running {
		if has(in.manifest, pluginsdk.CapNotifyDeliver) {
			names = append(names, name)
		}
	}
	h.mu.Unlock()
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
	if !slices.ContainsFunc(ps, func(p store.Plugin) bool { return hasGrant(p.Grants, pluginsdk.CapNotifyDeliver) }) {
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
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for name, in := range h.running {
		if has(in.manifest, pluginsdk.CapNotifyDeliver) {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

func (h *Host) broadcast(e pluginsdk.Event) {
	h.mu.Lock()
	names := make([]string, 0, len(h.running))
	for name := range h.running {
		names = append(names, name)
	}
	h.mu.Unlock()
	for _, name := range names {
		go h.post(context.Background(), name, e)
	}
}

// Run syncs the plugins every hour until ctx ends.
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
			h.mu.Lock()
			names := make([]string, 0, len(h.running))
			for name := range h.running {
				names = append(names, name)
			}
			h.mu.Unlock()
			for _, name := range names {
				if !h.asleep(name) { // it is told on waking
					h.Sync(ctx, name)
				}
			}
		}
	}
}

// post delivers e to plugin name, if it runs and asked for that kind of event, trying a few
// times.
func (h *Host) post(ctx context.Context, name string, e pluginsdk.Event) {
	want := pluginsdk.CapProjects
	if e.Kind == pluginsdk.EventNotify {
		want = pluginsdk.CapNotifyDeliver
	}
	if in := h.instance(name); in == nil || !has(in.manifest, want) {
		return
	}
	in, done, err := h.use(ctx, name)
	if err != nil || in == nil {
		h.log().Warn("plugin did not take an event", "plugin", name, "event", e.Kind, "err", cmp.Or(err, errGone))
		return
	}
	defer done()
	body, _ := json.Marshal(e)
	err = nil
	for try := 0; try < eventTries; try++ {
		if try > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Duration(try) * 2 * time.Second):
			}
		}
		if err = in.deliver(ctx, body); err == nil {
			return
		}
	}
	h.log().Warn("plugin did not take an event", "plugin", name, "event", e.Kind, "err", err)
}

func (in *instance) deliver(ctx context.Context, body []byte) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "POST", "http://plugin"+pluginsdk.PathEvents, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := in.client.Do(req)
	if err != nil {
		return err
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("events: %s", resp.Status)
	}
	return nil
}
