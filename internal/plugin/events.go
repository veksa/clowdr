package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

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

// alertsInFlight bounds the alerts on their way: a burst of them (a crash loop of many
// services) drops the excess rather than piling up goroutines.
const alertsInFlight = 32

// Alert passes an alert of the server to the plugins that take them. It never blocks.
func (h *Host) Alert(a pluginsdk.Alert) {
	h.mu.Lock()
	if h.inFlight == nil {
		h.inFlight = make(chan struct{}, alertsInFlight)
	}
	var names []string
	for name, in := range h.running {
		if has(in.manifest, pluginsdk.CapAlerts) {
			names = append(names, name)
		}
	}
	h.mu.Unlock()
	for _, name := range names {
		select {
		case h.inFlight <- struct{}{}:
			go func() {
				defer func() { <-h.inFlight }()
				h.post(context.Background(), name, pluginsdk.Event{Kind: pluginsdk.EventAlert, Alert: &a})
			}()
		default:
			h.log().Warn("alert dropped: too many on their way", "plugin", name, "kind", a.Kind)
		}
	}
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
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			h.mu.Lock()
			names := make([]string, 0, len(h.running))
			for name := range h.running {
				names = append(names, name)
			}
			h.mu.Unlock()
			for _, name := range names {
				h.Sync(ctx, name)
			}
		}
	}
}

// post delivers e to plugin name, if it runs and asked for that kind of event, trying a few
// times.
func (h *Host) post(ctx context.Context, name string, e pluginsdk.Event) {
	want := pluginsdk.CapProjects
	if e.Kind == pluginsdk.EventAlert {
		want = pluginsdk.CapAlerts
	}
	in := h.instance(name)
	if in == nil || !has(in.manifest, want) {
		return
	}
	body, _ := json.Marshal(e)
	var err error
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
