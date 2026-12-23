package deploy

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/veksa/clowdr/internal/runtime"
	"github.com/veksa/clowdr/internal/spec"
	"github.com/veksa/clowdr/internal/store"
)

func sleepySpec() spec.Service {
	s := serverSpec()
	s.SleepAfter = 15 * time.Minute
	return s
}

// idleFor makes the last request to the service this long ago.
func (f *fixture) idleFor(t *testing.T, service string, d time.Duration) {
	t.Helper()
	svc, err := f.st.Service("shop", service)
	if err != nil {
		t.Fatal(err)
	}
	n := f.e.nap("shop", service)
	n.mu.Lock()
	n.release, n.used = svc.Current, time.Now().Add(-d)
	n.mu.Unlock()
}

// asleep deploys the service and lets it fall asleep.
func (f *fixture) asleep(t *testing.T, s spec.Service) store.Release {
	t.Helper()
	rel, err := f.deploy(t, "v1", s)
	if err != nil {
		t.Fatal(err)
	}
	f.idleFor(t, s.Name, s.SleepAfter)
	f.e.SleepIdle(context.Background())
	f.want(t, s.Name, true)
	return rel
}

// want checks that the service sleeps with no container running, or is awake with all of them.
func (f *fixture) want(t *testing.T, service string, asleep bool) store.Service {
	t.Helper()
	svc, err := f.st.Service("shop", service)
	if err != nil {
		t.Fatal(err)
	}
	running := 0
	if !asleep {
		running = svc.Spec.Replicas
	}
	if got := f.d.RunningWith("shop-" + service + "-"); svc.Asleep != asleep || len(got) != running {
		t.Fatalf("asleep %v with %v running, want asleep %v", svc.Asleep, got, asleep)
	}
	return svc
}

func (f *fixture) reach(t *testing.T) string {
	t.Helper()
	target, done, err := f.e.Reach(context.Background(), "shop", "server", "GET /")
	if err != nil {
		t.Fatal(err)
	}
	done()
	return target
}

func TestSleepAndWake(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	var events []string
	f.e.hooks.OnEvent = func(_ context.Context, _, _, kind string, failed bool, msg string) {
		events = append(events, fmt.Sprintf("%s %v %s", kind, failed, msg))
	}
	if _, err := f.deploy(t, "v1", sleepySpec()); err != nil {
		t.Fatal(err)
	}
	// The first look starts the count: a clowdrd that just started knows of no request.
	f.e.SleepIdle(ctx)
	f.want(t, "server", false)
	f.idleFor(t, "server", 14*time.Minute)
	f.e.SleepIdle(ctx)
	f.want(t, "server", false)

	conf := f.conf(t)
	reloads := f.nginx.Reloads
	f.idleFor(t, "server", 15*time.Minute)
	f.e.SleepIdle(ctx)
	f.want(t, "server", true)

	if got := f.reach(t); got != "shop-server-r1-1:3000" {
		t.Fatalf("target %q", got)
	}
	f.want(t, "server", false)
	if f.nginx.Reloads != reloads || f.conf(t) != conf {
		t.Fatal("nginx was touched to sleep or wake")
	}
	// The request that woke it is the last one: it does not fall asleep right after.
	f.e.SleepIdle(ctx)
	f.want(t, "server", false)

	if len(events) != 3 || !strings.HasPrefix(events[1], "sleep false ") || !strings.HasPrefix(events[2], "wake false woke in ") || !strings.HasSuffix(events[2], "for GET /") {
		t.Fatalf("events %q", events)
	}
}

func TestServicesWithoutSleepAfterStayUp(t *testing.T) {
	f := newFixture(t)
	if _, err := f.deploy(t, "v1", serverSpec()); err != nil {
		t.Fatal(err)
	}
	f.idleFor(t, "server", 1000*time.Hour)
	f.e.SleepIdle(context.Background())
	f.want(t, "server", false)
	if strings.Contains(f.conf(t), "api.sock") || strings.Contains(f.conf(t), "__wake") {
		t.Fatalf("goes through clowdrd:\n%s", f.conf(t))
	}
	// Nor does one that no request reaches, as in an env where it has no domain.
	s := sleepySpec()
	s.Domains = nil
	if _, err := f.deploy(t, "v2", s); err != nil {
		t.Fatal(err)
	}
	f.idleFor(t, "server", time.Hour)
	f.e.SleepIdle(context.Background())
	f.want(t, "server", false)
}

func TestOpenRequestKeepsAwake(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if _, err := f.deploy(t, "v1", sleepySpec()); err != nil {
		t.Fatal(err)
	}
	_, done, err := f.e.Reach(ctx, "shop", "server", "GET /ws")
	if err != nil {
		t.Fatal(err)
	}
	f.idleFor(t, "server", time.Hour)
	f.e.SleepIdle(ctx)
	f.want(t, "server", false)
	done() // the idle time starts when it ends
	f.e.SleepIdle(ctx)
	f.want(t, "server", false)
}

func TestConcurrentWakes(t *testing.T) {
	f := newFixture(t)
	s := sleepySpec()
	s.Replicas = 2
	f.asleep(t, s)
	var wakes atomic.Int32
	f.e.hooks.OnEvent = func(_ context.Context, _, _, kind string, _ bool, _ string) {
		if kind == "wake" {
			wakes.Add(1)
		}
	}
	var wg sync.WaitGroup
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, done, err := f.e.Reach(context.Background(), "shop", "server", "GET /")
			if err != nil {
				t.Error(err)
				return
			}
			done()
		}()
	}
	wg.Wait()
	f.want(t, "server", false)
	if wakes.Load() != 1 {
		t.Fatalf("%d wakes", wakes.Load())
	}
}

// Requests and falling asleep race: whoever got a target has a running container.
func TestRequestsRaceWithSleep(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if _, err := f.deploy(t, "v1", sleepySpec()); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				f.idleFor(t, "server", time.Hour)
				f.e.SleepIdle(ctx)
			}
		}
	}()
	for range 100 {
		_, done, err := f.e.Reach(ctx, "shop", "server", "GET /")
		if err != nil {
			t.Fatal(err)
		}
		if len(f.d.RunningWith("shop-server-")) != 1 {
			t.Fatal("a request was let through to a stopped container")
		}
		done()
	}
	close(stop)
	wg.Wait()
}

func TestWakeFails(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.asleep(t, sleepySpec())
	var failed atomic.Int32
	f.e.hooks.OnEvent = func(_ context.Context, _, _, kind string, bad bool, _ string) {
		if kind == "wake" && bad {
			failed.Add(1)
		}
	}
	f.sick["clowdr.local/shop/server:v1"] = true
	for range 3 { // the later ones get the same answer, without one more try each
		if _, _, err := f.e.Reach(ctx, "shop", "server", "GET /"); !errors.Is(err, ErrHealth) {
			t.Fatalf("err %v", err)
		}
	}
	if failed.Load() != 1 {
		t.Fatalf("%d failed wakes", failed.Load())
	}
	f.want(t, "server", true) // not left running half dead

	// Better again: a request after the pause wakes it.
	delete(f.sick, "clowdr.local/shop/server:v1")
	n := f.e.nap("shop", "server")
	n.mu.Lock()
	n.failed = time.Now().Add(-wakeRetry)
	n.mu.Unlock()
	f.reach(t)
	f.want(t, "server", false)
}

func TestSlowWakeOutlivesItsRequest(t *testing.T) {
	f := newFixture(t)
	f.asleep(t, sleepySpec())
	f.e.wakeWait = 20 * time.Millisecond
	unlock := f.e.lock("shop", "server") // an operation the wake has to wait for
	if _, _, err := f.e.Reach(context.Background(), "shop", "server", "GET /"); !errors.Is(err, ErrWaking) {
		t.Fatalf("err %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := f.e.Reach(ctx, "shop", "server", "GET /"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v", err)
	}
	unlock()
	f.e.wakeWait = time.Second
	f.reach(t)
	f.want(t, "server", false)
}

func TestOperationsOnASleepingService(t *testing.T) {
	ctx := context.Background()
	nop := func(string, ...any) {}
	for name, op := range map[string]func(*fixture) error{
		"deploy": func(f *fixture) error { _, err := f.deploy(t, "v2", sleepySpec()); return err },
		"deploy stop-first": func(f *fixture) error {
			s := sleepySpec()
			s.Switch = spec.SwitchStopFirst
			_, err := f.deploy(t, "v2", s)
			return err
		},
		"restart": func(f *fixture) error { _, err := f.e.Restart(ctx, "shop", "server", "test", nop); return err },
		"scale":   func(f *fixture) error { _, err := f.e.Scale(ctx, "shop", "server", 2, "test", nop); return err },
		"start":   func(f *fixture) error { return f.e.Start(ctx, "shop", "server", nop) },
		"exec":    func(f *fixture) error { _, _, err := f.e.Exec(ctx, "shop", "server", 1, []string{"true"}); return err },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.asleep(t, sleepySpec())
			if err := op(f); err != nil {
				t.Fatal(err)
			}
			f.e.WaitDrains()
			f.want(t, "server", false)
			f.e.SleepIdle(ctx) // awake for the whole of sleep_after
			f.want(t, "server", false)
			f.reach(t)
		})
	}
}

func TestRollbackOfASleepingService(t *testing.T) {
	f := newFixture(t)
	if _, err := f.deploy(t, "v0", sleepySpec()); err != nil {
		t.Fatal(err)
	}
	f.asleep(t, sleepySpec())
	rel, err := f.e.Rollback(context.Background(), "shop", "server", 0, "test", func(string, ...any) {})
	if err != nil {
		t.Fatal(err)
	}
	f.e.WaitDrains()
	f.want(t, "server", false)
	if rel.Version != "v0" {
		t.Fatalf("%+v", rel)
	}
}

func TestFailedDeployLeavesItAsleep(t *testing.T) {
	for _, sw := range []string{"", spec.SwitchStopFirst} {
		f := newFixture(t)
		r1 := f.asleep(t, sleepySpec())
		f.sick["clowdr.local/shop/server:v2"] = true
		s := sleepySpec()
		s.Switch = sw
		if _, err := f.deploy(t, "v2", s); !errors.Is(err, ErrHealth) {
			t.Fatalf("switch %q: %v", sw, err)
		}
		if svc := f.want(t, "server", true); svc.Current != r1.ID {
			t.Fatalf("switch %q: %+v", sw, svc)
		}
		f.reach(t)
		f.want(t, "server", false)
	}
}

func TestStopAndStartASleepingService(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.asleep(t, sleepySpec())
	if err := f.e.Stop(ctx, "shop", "server"); err != nil {
		t.Fatal(err)
	}
	if svc, _ := f.st.Service("shop", "server"); !svc.Stopped || svc.Asleep {
		t.Fatalf("%+v", svc)
	}
	// A stopped service is not woken, whoever asks.
	if _, _, err := f.e.Reach(ctx, "shop", "server", "GET /"); !errors.Is(err, ErrStopped) {
		t.Fatalf("err %v", err)
	}
	if got := f.d.RunningWith("shop-server-"); len(got) != 0 {
		t.Fatalf("running %v", got)
	}
	f.idleFor(t, "server", time.Hour)
	f.e.SleepIdle(ctx)
	if svc, _ := f.st.Service("shop", "server"); svc.Asleep {
		t.Fatal("a stopped service fell asleep")
	}
	if err := f.e.Start(ctx, "shop", "server", func(string, ...any) {}); err != nil {
		t.Fatal(err)
	}
	f.want(t, "server", false)
}

func TestSleepWaitsForNoOperation(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if _, err := f.deploy(t, "v1", sleepySpec()); err != nil {
		t.Fatal(err)
	}
	f.idleFor(t, "server", time.Hour)
	unlock := f.e.lock("shop", "server")
	f.e.SleepIdle(ctx) // returns at once
	f.want(t, "server", false)
	unlock()
	gate := f.e.gate("shop")
	gate.Lock() // a rename
	f.e.SleepIdle(ctx)
	f.want(t, "server", false)
	gate.Unlock()
	f.e.SleepIdle(ctx)
	f.want(t, "server", true)
}

func TestSleepSurvivesARestartOfClowdrd(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	rel := f.asleep(t, sleepySpec())
	// Killed between the mark and the stop, or in the middle of a wake.
	f.d.ContainerStart(ctx, rel.Containers[0])
	if err := f.e.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	f.want(t, "server", true)
	if err := f.e.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	f.want(t, "server", true)
	f.e.naps.Clear()
	f.reach(t)
	f.want(t, "server", false)
}

func TestSleepingServiceKeepsItsMemory(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.d.MemTotal = 1 << 30
	if _, err := f.deploy(t, "v1", sleepySpec()); err != nil {
		t.Fatal(err)
	}
	free, _ := f.e.freeMemory(ctx)
	used, _ := f.e.projectMemory("shop", "")
	f.idleFor(t, "server", time.Hour)
	f.e.SleepIdle(ctx)
	f.want(t, "server", true)
	freeAsleep, _ := f.e.freeMemory(ctx)
	usedAsleep, _ := f.e.projectMemory("shop", "")
	if free != freeAsleep || used != usedAsleep || used == 0 {
		t.Fatalf("free %d and %d asleep, used %d and %d asleep", free, freeAsleep, used, usedAsleep)
	}
}

func TestRenameWakesASleepingService(t *testing.T) {
	f := newFixture(t)
	f.asleep(t, sleepySpec())
	if err := f.e.RenameProject(context.Background(), "shop", "store", "test", func(string, ...any) {}); err != nil {
		t.Fatal(err)
	}
	f.e.WaitDrains()
	svc, err := f.st.Service("store", "server")
	if err != nil || svc.Asleep {
		t.Fatalf("%+v %v", svc, err)
	}
	if got := f.d.RunningWith("store-server-"); len(got) != 1 {
		t.Fatalf("running %v", got)
	}
	if conf := f.confOf("store"); !strings.Contains(conf, "X-Clowdr-Service store/server;") {
		t.Fatalf("conf:\n%s", conf)
	}
	if _, done, err := f.e.Reach(context.Background(), "store", "server", "GET /"); err != nil {
		t.Fatal(err)
	} else {
		done()
	}
}

func TestDialContainerThatDoesNotRun(t *testing.T) {
	f := newFixture(t)
	for _, target := range []string{"missing:3000", "no-port"} {
		if c, err := f.e.DialContainer(context.Background(), "tcp", target); err == nil {
			c.Close()
			t.Fatalf("%s: connected", target)
		}
	}
	if _, err := f.d.ContainerCreate(context.Background(), runtime.ContainerConfig{Name: "other"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.DialContainer(context.Background(), "tcp", "other:1"); err == nil || err.Error() != "dial tcp: other does not run" {
		t.Fatalf("err %v", err)
	}
}
