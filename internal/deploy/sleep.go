package deploy

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"sync"
	"time"

	"github.com/veksa/clowdr/internal/runtime"
	"github.com/veksa/clowdr/internal/spec"
	"github.com/veksa/clowdr/internal/store"
)

// A service with sleep_after (spec.Service.SleepAfter) does nothing between requests, so it need
// not run between them. nginx passes its requests to clowdrd (ingress.ViaServiceRoute), which
// counts them, stops the containers once none came for that long, and starts them again for the
// next one, which waits until they are healthy. The state says that a service sleeps, so a new
// clowdrd knows it too.

var (
	// ErrWaking is a request that waited spec.WakeWait: the service goes on waking without it.
	ErrWaking = errors.New("it is still starting")
	// ErrStopped is a request for a service that does not run and is not to be woken.
	ErrStopped = errors.New("it is stopped")
)

// wakeRetry is how long after a failed wake requests get its error instead of one more try.
const wakeRetry = 15 * time.Second

// nap is what clowdrd remembers of the requests of one service that may sleep.
type nap struct {
	mu      sync.Mutex
	active  int       // requests on their way, open WebSockets among them
	used    time.Time // when the last one ended
	release uint64    // the release used counts for: a new one starts a new count
	waking  *waking   // the wake every request of a sleeping service waits for
	failed  time.Time // when the last wake failed, with err
	err     error
}

type waking struct {
	done chan struct{}
	err  error
}

func (e *Engine) nap(project, service string) *nap {
	n, _ := e.naps.LoadOrStore(project+"/"+service, &nap{})
	return n.(*nap)
}

// use adds d to the requests on their way and starts the idle time again.
func (n *nap) use(d int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.active += d
	n.used = time.Now()
}

// Reach returns the container (host:port, for DialContainer) that takes one request to a service
// that may sleep, woken if it does; done ends the request. cause says in the journal what woke it.
func (e *Engine) Reach(ctx context.Context, project, service, cause string) (target string, done func(), err error) {
	svc, done, err := e.hold(ctx, project, service, cause)
	if err != nil {
		return "", nil, err
	}
	if svc.Stopped {
		done()
		return "", nil, ErrStopped
	}
	cur, err := e.Store.Release(project, service, svc.Current)
	if err != nil || len(cur.Containers) == 0 {
		done()
		return "", nil, errors.New("service has no active release")
	}
	ts := targets(cur.Containers, svc.Spec.Port)
	return ts[rand.IntN(len(ts))], done, nil
}

// hold keeps a service from falling asleep until done, and wakes it if it sleeps.
func (e *Engine) hold(ctx context.Context, project, service, cause string) (svc store.Service, done func(), err error) {
	if svc, err = e.Store.Service(project, service); err != nil {
		return svc, nil, err
	}
	n := e.nap(project, service)
	n.use(1)
	done = func() { n.use(-1) }
	// Read after it was counted: sleep looks at the count and marks the service in one step.
	if svc, err = e.Store.Service(project, service); err == nil && svc.Asleep {
		if err = e.awaken(ctx, n, project, service, cause); err == nil {
			svc, err = e.Store.Service(project, service)
		}
	}
	if err != nil {
		done()
		return svc, nil, err
	}
	return svc, done, nil
}

// awaken waits for the service to wake, starting the wake if no other request did. A request that
// goes away or gives up does not cut it short.
func (e *Engine) awaken(ctx context.Context, n *nap, project, service, cause string) error {
	n.mu.Lock()
	if n.waking == nil && n.err != nil && time.Since(n.failed) < wakeRetry {
		defer n.mu.Unlock()
		return n.err
	}
	w := n.waking
	if w == nil {
		w = &waking{done: make(chan struct{})}
		n.waking = w
		go func() {
			w.err = e.wakeNow(project, service, cause)
			n.mu.Lock()
			n.waking, n.err, n.failed = nil, w.err, time.Now()
			n.mu.Unlock()
			close(w.done)
		}()
	}
	n.mu.Unlock()
	t := time.NewTimer(e.wakeWait)
	defer t.Stop()
	select {
	case <-w.done:
		return w.err
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return ErrWaking
	}
}

// wakeNow wakes the service once no deploy or stop of it is under way: one may have started it.
func (e *Engine) wakeNow(project, service, cause string) error {
	defer e.lock(project, service)()
	svc, err := e.Store.Service(project, service)
	if err != nil || !svc.Asleep {
		return err
	}
	return e.wake(context.Background(), svc, cause)
}

// wake starts the containers of a sleeping service and waits until they are healthy; the caller
// keeps other operations on it out. If they do not get there, they are stopped again and the
// service sleeps on.
func (e *Engine) wake(ctx context.Context, svc store.Service, cause string) error {
	start := time.Now()
	cur, err := e.Store.Release(svc.Project, svc.Name, svc.Current)
	if err != nil {
		return errors.New("service has no active release")
	}
	// Someone waits for the first answer; a deploy checks the release more than once.
	s := cur.Spec
	s.Health.Successes, s.Health.Interval = 1, min(s.Health.Interval, 200*time.Millisecond)
	err = func() error {
		for _, c := range cur.Containers {
			if err := e.Docker.ContainerStart(ctx, c); err != nil {
				return fmt.Errorf("start %s: %w", c, err)
			}
		}
		for _, c := range cur.Containers {
			if err := e.waitHealthy(ctx, svc.Project, s, c, func(string, ...any) {}); err != nil {
				return err
			}
		}
		return e.Store.SetAsleep(svc.Project, svc.Name, false)
	}()
	if err != nil {
		e.stopAll(context.WithoutCancel(ctx), cur)
		e.event(ctx, svc.Project, svc.Name, "wake", true, "did not wake: "+err.Error())
		return err
	}
	e.event(ctx, svc.Project, svc.Name, "wake", false, fmt.Sprintf("woke in %s for %s", time.Since(start).Round(10*time.Millisecond), cause))
	return nil
}

func (e *Engine) stopAll(ctx context.Context, r store.Release) {
	for _, c := range r.Containers {
		if err := e.Docker.ContainerStop(ctx, c, r.Spec.StopGrace); err != nil {
			e.Log.Warn("stop container", "container", c, "err", err)
		}
	}
}

// SleepIdle puts the services to sleep that had no request for their SleepAfter. A clowdrd that
// just started, or a new release, starts the count again.
func (e *Engine) SleepIdle(ctx context.Context) {
	svcs, err := e.Store.Services("")
	if err != nil {
		e.Log.Error("sleep idle services", "err", err)
		return
	}
	specs := map[string][]spec.Service{}
	for _, v := range svcs {
		specs[v.Project] = append(specs[v.Project], v.Spec)
	}
	for _, v := range svcs {
		// one no request reaches (an env without its domains) would never wake
		if v.Spec.SleepAfter > 0 && spec.Reachable(specs[v.Project])[v.Name] && e.nap(v.Project, v.Name).idle(v) {
			e.sleep(ctx, v.Project, v.Name)
		}
	}
}

// idle reports whether v may go to sleep now.
func (n *nap) idle(v store.Service) bool {
	if v.Spec.SleepAfter <= 0 || v.Stopped || v.Asleep || v.Current == 0 {
		return false
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.release != v.Current {
		n.release, n.used = v.Current, time.Now()
	}
	return n.active == 0 && time.Since(n.used) >= v.Spec.SleepAfter
}

func (e *Engine) sleep(ctx context.Context, project, service string) {
	unlock, ok := e.tryLock(project, service)
	if !ok {
		return // a deploy or a rename is under way
	}
	defer unlock()
	svc, err := e.Store.Service(project, service)
	if err != nil {
		return
	}
	cur, err := e.Store.Release(project, service, svc.Current)
	if err != nil {
		return
	}
	n := e.nap(project, service)
	if !n.idle(svc) {
		return
	}
	// The mark and the last look at the count are one step (hold counts a request, then looks for
	// the mark); a request that comes from here on waits for the lock and starts them again.
	n.mu.Lock()
	if n.active > 0 {
		n.mu.Unlock()
		return
	}
	err = e.Store.SetAsleep(project, service, true)
	n.mu.Unlock()
	if err != nil {
		e.Log.Error("sleep", "service", project+"/"+service, "err", err)
		return
	}
	e.stopAll(ctx, cur)
	e.event(ctx, project, service, "sleep", false, fmt.Sprintf("sleeps until its next request: none for %s", svc.Spec.SleepAfter))
}

// sleeping are the containers of the services that sleep.
func (e *Engine) sleeping() (map[string]bool, error) {
	svcs, err := e.Store.Services("")
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, v := range svcs {
		if !v.Asleep {
			continue
		}
		r, err := e.Store.Release(v.Project, v.Name, v.Current)
		if err != nil {
			return nil, err
		}
		for _, c := range r.Containers {
			out[c] = true
		}
	}
	return out, nil
}

// DialContainer connects to a target of Reach. The address is asked from docker each time: it
// changes when the container starts again.
func (e *Engine) DialContainer(ctx context.Context, network, target string) (net.Conn, error) {
	name, port, err := net.SplitHostPort(target)
	if err != nil {
		return nil, err
	}
	ci, err := e.Docker.ContainerInspect(ctx, name)
	if err != nil {
		return nil, &net.OpError{Op: "dial", Net: network, Err: err}
	}
	ip := ci.NetworkSettings.Networks[NetworkName(ci.Config.Labels[runtime.LabelProject])].IPAddress
	if ip == "" {
		return nil, &net.OpError{Op: "dial", Net: network, Err: fmt.Errorf("%s does not run", name)}
	}
	d := net.Dialer{Timeout: 5 * time.Second}
	return d.DialContext(ctx, network, net.JoinHostPort(ip, port))
}
