package plugin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/veksa/clowdr/pluginsdk"
)

// A plugin whose manifest says OnDemand does nothing between calls, so it need not run between
// them: clowdrd stops its container once no call came for idleAfter, and starts it again on the
// next call — a route, a hook, a command, an event, a notification. A stopped container counts
// nothing against the server. Developer plugins never sleep.

// errGone is a plugin that stopped running while a call was on its way to it.
var errGone = errors.New("it does not run now")

// idleAfter is how long an on-demand plugin runs without a call before it is stopped.
const idleAfter = 10 * time.Minute

// use returns the instance of plugin name, woken if it sleeps, for one call; done ends the call.
// It returns nil when the plugin does not run (or did not wake).
func (h *Host) use(ctx context.Context, name string) (in *instance, done func(), err error) {
	in = h.instance(name)
	if in == nil {
		return nil, nil, nil
	}
	in.mu.Lock()
	if in.asleep {
		in.mu.Unlock()
		in.waking.Lock()
		in.mu.Lock()
		if in.asleep { // not woken by the call this one waited for
			in.mu.Unlock()
			// a caller that goes away does not cut the wake short: the container would run
			// while taken for asleep, never put to sleep again (waitManifest is bounded)
			err := h.wake(context.WithoutCancel(ctx), name, in)
			in.mu.Lock()
			if err != nil {
				in.mu.Unlock()
				in.waking.Unlock()
				return nil, nil, err
			}
			in.asleep = false
			// the projects it was not told about while it slept
			go h.Sync(context.WithoutCancel(ctx), name)
		}
		in.waking.Unlock()
	}
	in.active++
	in.mu.Unlock()
	return in, func() {
		in.mu.Lock()
		in.active--
		in.used = time.Now()
		in.mu.Unlock()
	}, nil
}

// wake starts the container of a sleeping plugin and waits for its manifest; in.waking is held.
// sleepIdle leaves it alone meanwhile: it is still asleep for it.
func (h *Host) wake(ctx context.Context, name string, in *instance) error {
	if err := h.Docker.ContainerStart(ctx, containerName(name)); err != nil {
		return fmt.Errorf("plugin %s did not wake: %w", name, err)
	}
	_, err := h.waitManifest(ctx, in, "did not wake", name)
	return err
}

// sleepIdle stops the on-demand plugins that had no call for idleAfter. It waits for no install,
// upgrade, restart or removal: while one runs it leaves the plugins for the next round, as the
// container of a name may be about to be another one.
func (h *Host) sleepIdle(ctx context.Context) {
	if !h.installing.TryLock() {
		return
	}
	defer h.installing.Unlock()
	ins := h.runningWhere(func(name string, in *instance) bool {
		_, dev := h.Dev[name]
		return !dev && in.manifest.OnDemand
	})
	now := time.Now()
	for name, in := range ins {
		in.mu.Lock()
		if !in.asleep && in.active == 0 && now.Sub(in.used) >= idleAfter {
			if in.manifest.Status {
				// what it says while it sleeps
				ps, err := in.status(ctx)
				if err != nil {
					ps = []pluginsdk.Problem{{Text: "it did not say what is wrong with it before it went to sleep: " + err.Error()}}
				}
				in.problems = ps
			}
			if err := h.Docker.ContainerStop(ctx, containerName(name), stopGrace); err != nil {
				h.log().Warn("plugin: stop an idle plugin", "plugin", name, "err", err)
			} else {
				in.asleep = true
				h.log().Info("plugin sleeps until its next call", "plugin", name)
			}
		}
		in.mu.Unlock()
	}
}

// asleep reports whether plugin name sleeps now.
func (h *Host) asleep(name string) bool {
	in := h.instance(name)
	if in == nil {
		return false
	}
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.asleep
}

// closeWith ends a call when body is closed.
type closeWith struct {
	io.ReadCloser
	done func()
}

func (c closeWith) Close() error {
	err := c.ReadCloser.Close()
	c.done()
	return err
}
