package deploy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/veksa/clowdr/internal/deploy/fake"
	"github.com/veksa/clowdr/internal/runtime"
	"github.com/veksa/clowdr/internal/spec"
	"github.com/veksa/clowdr/internal/store"
)

// pushMigrate makes the migrate image of tag local and a job that prints out and exits.
func (f *fixture) pushMigrate(tag string, exit int, out ...string) *spec.Migrate {
	ref := MigrateImage("shop", "server", tag)
	f.d.Local[ref] = true
	f.d.Jobs[ref] = &fake.Job{Exit: exit, Output: out}
	return &spec.Migrate{Image: ref}
}

// deployMigrate deploys tag with its migrate image run first; log collects the progress.
func (f *fixture) deployMigrate(t *testing.T, tag string, m *spec.Migrate, log *[]string) (store.Release, error) {
	t.Helper()
	rel, err := f.e.Deploy(context.Background(), Request{
		Project: "shop", Spec: serverSpec(), Image: f.push(tag), Version: tag, Author: "test",
		Migrate: m, RunMigrate: true,
	}, func(format string, a ...any) {
		if log != nil {
			*log = append(*log, fmt.Sprintf(format, a...))
		}
	})
	f.e.WaitDrains()
	return rel, err
}

func (f *fixture) setEnv(t *testing.T, env map[string]string) {
	t.Helper()
	svc, err := f.st.Service("shop", "server")
	if err != nil {
		t.Fatal(err)
	}
	svc.Env = env
	if err := f.st.PutService(svc); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) migrateContainers() []string {
	cs, _ := f.d.Containers(context.Background(), runtime.LabelRole+"="+RoleMigrate)
	var out []string
	for _, c := range cs {
		out = append(out, c.Name())
	}
	return out
}

// A migrate run happens before the new release starts, with the service's env and the action,
// and its container is gone afterwards.
func TestDeployRunsMigrateFirst(t *testing.T) {
	f := newFixture(t)
	if _, err := f.deploy(t, "v1", serverSpec()); err != nil {
		t.Fatal(err)
	}
	f.setEnv(t, map[string]string{"DATABASE_URL": "postgres://app:s3cretpass@db:5432/shop"})
	var log []string
	m := f.pushMigrate("v2", 0, "applying 2 migrations", "connected to postgresql://app:s3cretpass@db/shop")
	rel, err := f.deployMigrate(t, "v2", m, &log)
	if err != nil {
		t.Fatal(err)
	}
	if !rel.Migrated || rel.Migrate == nil || rel.Migrate.Image != m.Image {
		t.Errorf("release: migrated=%v migrate=%+v", rel.Migrated, rel.Migrate)
	}
	if rel.Migrate.Timeout != spec.MigrateTimeout || rel.Migrate.Memory != spec.MigrateMemory {
		t.Errorf("defaults not applied: %+v", rel.Migrate)
	}
	if len(f.d.Ran) != 1 {
		t.Fatalf("migrate runs: %d", len(f.d.Ran))
	}
	ran := f.d.Ran[0]
	for _, want := range []string{"DATABASE_URL=postgres://app:s3cretpass@db:5432/shop", "CLOWDR_MIGRATE_ACTION=apply", fmt.Sprintf("CLOWDR_RELEASE=%d", rel.ID), "CLOWDR_PROJECT=shop", "CLOWDR_SERVICE=server"} {
		if !slices.Contains(ran.Env, want) {
			t.Errorf("env lacks %s: %v", want, ran.Env)
		}
	}
	if got := f.migrateContainers(); len(got) > 0 {
		t.Errorf("migrate containers left: %v", got)
	}
	all := strings.Join(log, "\n")
	if strings.Contains(all, "s3cretpass") {
		t.Errorf("a secret reached the deploy output:\n%s", all)
	}
	if !strings.Contains(all, "applying 2 migrations") {
		t.Errorf("migrate output not streamed:\n%s", all)
	}
	// migrate first, then the new release
	mi := slices.IndexFunc(log, func(l string) bool { return strings.Contains(l, "migrate (apply) done") })
	si := slices.IndexFunc(log, func(l string) bool { return strings.Contains(l, "start") })
	if mi < 0 || si >= 0 && si < mi {
		t.Errorf("migrate did not run before the start (migrate at %d, start at %d):\n%s", mi, si, all)
	}
}

// The migrate container runs as nobody (the image runs as root), with a read-only root, no
// capabilities, no ports and no network alias, inside the memory limit.
func TestMigrateContainerIsLockedDown(t *testing.T) {
	f := newFixture(t)
	m := f.pushMigrate("v1", 0)
	m.Memory = 64 << 20
	if _, err := f.deployMigrate(t, "v1", m, nil); err != nil {
		t.Fatal(err)
	}
	c := f.d.Ran[0]
	switch {
	case !c.ReadOnly || c.Tmpfs["/tmp"] == "":
		t.Errorf("root not read-only with a /tmp: %+v %v", c.ReadOnly, c.Tmpfs)
	case !c.DropAllCaps || !c.Hardened:
		t.Errorf("capabilities: drop=%v hardened=%v", c.DropAllCaps, c.Hardened)
	case c.User != nobody || !slices.Contains(c.Env, "HOME=/tmp"):
		t.Errorf("user %q env %v", c.User, c.Env)
	case len(c.Ports) > 0 || len(c.Aliases) > 0:
		t.Errorf("reachable: ports %v aliases %v", c.Ports, c.Aliases)
	case c.Network != NetworkName("shop"):
		t.Errorf("network %q", c.Network)
	case c.Memory != 64<<20 || c.Restart != "no":
		t.Errorf("memory %d restart %q", c.Memory, c.Restart)
	case c.Labels[runtime.LabelRole] != RoleMigrate:
		t.Errorf("labels %v", c.Labels)
	}

	// An image with its own non-root USER keeps it.
	f.d.Users[MigrateImage("shop", "server", "v2")] = "node"
	if _, err := f.deployMigrate(t, "v2", f.pushMigrate("v2", 0), nil); err != nil {
		t.Fatal(err)
	}
	if u := f.d.Ran[1].User; u != "" {
		t.Errorf("image USER overridden with %q", u)
	}
}

// A failed migration fails the deploy before the new release starts: the old one keeps
// serving, untouched, and the error carries the end of the output.
func TestMigrateFailureKeepsOldRelease(t *testing.T) {
	f := newFixture(t)
	r1, err := f.deploy(t, "v1", serverSpec())
	if err != nil {
		t.Fatal(err)
	}
	before := f.d.RunningWith("shop-server-")
	var events []string
	f.e.hooks.OnEvent = func(_ context.Context, _, _, kind string, failed bool, msg string) {
		events = append(events, fmt.Sprintf("%s %v %s", kind, failed, msg))
	}
	rel, err := f.deployMigrate(t, "v2", f.pushMigrate("v2", 1, "Error: P3009 migrate found failed migrations", "password=hunter2xyz"), nil)
	if !errors.Is(err, ErrMigrate) {
		t.Fatalf("err = %v, want ErrMigrate", err)
	}
	for _, want := range []string{"exited with code 1", "P3009", "untouched"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q: %v", want, err)
		}
	}
	if strings.Contains(err.Error(), "hunter2xyz") {
		t.Errorf("a secret in the error: %v", err)
	}
	if rel.Status != store.StatusFailed || rel.Migrated {
		t.Errorf("release: %s migrated=%v", rel.Status, rel.Migrated)
	}
	svc, _ := f.st.Service("shop", "server")
	if svc.Current != r1.ID {
		t.Errorf("current = r%d, want r%d", svc.Current, r1.ID)
	}
	if after := f.d.RunningWith("shop-server-"); !slices.Equal(after, before) {
		t.Errorf("running containers changed: %v -> %v", before, after)
	}
	if got := f.migrateContainers(); len(got) > 0 {
		t.Errorf("migrate containers left: %v", got)
	}
	if !strings.Contains(f.conf(t), before[0]) {
		t.Errorf("ingress no longer points at the old release:\n%s", f.conf(t))
	}
	if len(events) != 1 || !strings.HasPrefix(events[0], "deploy true") {
		t.Errorf("events = %q, want one failed deploy", events)
	}
}

// A migration that outlives its timeout is stopped and removed, and the deploy fails.
func TestMigrateTimeout(t *testing.T) {
	f := newFixture(t)
	m := f.pushMigrate("v1", 0, "waiting for a lock")
	f.d.Jobs[m.Image].Hold = make(chan struct{}) // never exits
	m.Timeout = time.Second
	start := time.Now()
	_, err := f.deployMigrate(t, "v1", m, nil)
	if !errors.Is(err, ErrMigrate) || !strings.Contains(err.Error(), "did not finish within 1s") || !strings.Contains(err.Error(), "waiting for a lock") {
		t.Fatalf("err = %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("timeout took %s", d)
	}
	if got := f.migrateContainers(); len(got) > 0 {
		t.Errorf("migrate container left after a timeout: %v", got)
	}
	if got := f.d.RunningWith("shop-server-"); len(got) > 0 {
		t.Errorf("the release started anyway: %v", got)
	}
}

func TestMigrateOOM(t *testing.T) {
	f := newFixture(t)
	m := f.pushMigrate("v1", 137)
	f.d.Jobs[m.Image].OOM = true
	if _, err := f.deployMigrate(t, "v1", m, nil); !errors.Is(err, ErrMigrate) || !strings.Contains(err.Error(), "out of memory") {
		t.Fatalf("err = %v", err)
	}
}

// A deploy refuses a migrate image that is not there, or another project's.
func TestDeployMigrateImageChecks(t *testing.T) {
	f := newFixture(t)
	if _, err := f.deployMigrate(t, "v1", &spec.Migrate{Image: MigrateImage("shop", "server", "nope")}, nil); err == nil || !strings.Contains(err.Error(), "not on the server") {
		t.Errorf("missing image: %v", err)
	}
	if _, err := f.deployMigrate(t, "v1", &spec.Migrate{Image: MigrateImage("blog", "server", "v1")}, nil); err == nil {
		t.Error("another project's migrate image ran")
	}
	if _, err := f.deployMigrate(t, "v1", &spec.Migrate{Image: "postgres:17"}, nil); err == nil {
		t.Error("a pulled image ran as a migration")
	}
	if len(f.d.Ran) > 0 {
		t.Errorf("ran: %v", f.d.Ran)
	}
}

// Rollback and restart keep the release's migrate image but never run it.
func TestRollbackAndRestartDoNotMigrate(t *testing.T) {
	f := newFixture(t)
	if _, err := f.deployMigrate(t, "v1", f.pushMigrate("v1", 0), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.deployMigrate(t, "v2", f.pushMigrate("v2", 0), nil); err != nil {
		t.Fatal(err)
	}
	ran := len(f.d.Ran)
	rb, err := f.e.Rollback(context.Background(), "shop", "server", 0, "test", func(string, ...any) {})
	if err != nil {
		t.Fatal(err)
	}
	f.e.WaitDrains()
	if rb.Migrated || rb.Migrate == nil || rb.Migrate.Image != MigrateImage("shop", "server", "v1") {
		t.Errorf("rollback release: migrated=%v migrate=%+v", rb.Migrated, rb.Migrate)
	}
	if _, err := f.e.Restart(context.Background(), "shop", "server", "test", func(string, ...any) {}); err != nil {
		t.Fatal(err)
	}
	f.e.WaitDrains()
	if len(f.d.Ran) != ran {
		t.Errorf("rollback or restart ran a migration: %d runs, want %d", len(f.d.Ran), ran)
	}
}

// clowctl migrate: status runs the current release's image with the read-only action and
// records no event; apply records one; --commit picks an older release.
func TestEngineMigrate(t *testing.T) {
	f := newFixture(t)
	if _, err := f.deployMigrate(t, "aaaaaaa1", f.pushMigrate("aaaaaaa1", 0), nil); err != nil {
		t.Fatal(err)
	}
	r2, err := f.deployMigrate(t, "bbbbbbb2", f.pushMigrate("bbbbbbb2", 0), nil)
	if err != nil {
		t.Fatal(err)
	}
	var events []string
	f.e.hooks.OnEvent = func(_ context.Context, _, _, kind string, failed bool, msg string) {
		events = append(events, kind)
	}
	rel, err := f.e.Migrate(context.Background(), MigrateRequest{Project: "shop", Service: "server", Action: MigrateStatus}, nil)
	if err != nil || rel.ID != r2.ID {
		t.Fatalf("status: r%d %v", rel.ID, err)
	}
	last := f.d.Ran[len(f.d.Ran)-1]
	if last.Image != MigrateImage("shop", "server", "bbbbbbb2") || !slices.Contains(last.Env, "CLOWDR_MIGRATE_ACTION=status") {
		t.Errorf("status ran %s with %v", last.Image, last.Env)
	}
	if len(events) > 0 {
		t.Errorf("status recorded events: %v", events)
	}
	if _, err := f.e.Migrate(context.Background(), MigrateRequest{Project: "shop", Service: "server", Action: MigrateApply, Version: "aaaaaaa"}, nil); err != nil {
		t.Fatal(err)
	}
	last = f.d.Ran[len(f.d.Ran)-1]
	if last.Image != MigrateImage("shop", "server", "aaaaaaa1") || !slices.Contains(last.Env, "CLOWDR_MIGRATE_ACTION=apply") {
		t.Errorf("apply --commit ran %s with %v", last.Image, last.Env)
	}
	if !slices.Equal(events, []string{"migrate"}) {
		t.Errorf("events = %v", events)
	}
	for _, c := range []struct {
		req  MigrateRequest
		want string
	}{
		{MigrateRequest{Project: "shop", Service: "server", Action: "drop"}, "unknown migrate action"},
		{MigrateRequest{Project: "shop", Service: "server", Action: MigrateStatus, Version: "abc"}, "7 characters"},
		{MigrateRequest{Project: "shop", Service: "server", Action: MigrateStatus, Version: "ccccccc"}, "no release"},
		{MigrateRequest{Project: "shop", Service: "nope", Action: MigrateStatus}, "not found"},
	} {
		if _, err := f.e.Migrate(context.Background(), c.req, nil); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v, want %q", c.req, err, c.want)
		}
	}

	// A release deployed without a migrate block has nothing to run.
	if _, err := f.deploy(t, "v3", serverSpec()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.Migrate(context.Background(), MigrateRequest{Project: "shop", Service: "server", Action: MigrateStatus}, nil); err == nil || !strings.Contains(err.Error(), "no migrate image") {
		t.Errorf("release without migrate: %v", err)
	}
}

// Two migrations of one project never run at once, even for different services.
func TestMigrateLockSerializesProject(t *testing.T) {
	f := newFixture(t)
	img := MigrateImage("shop", "server", "v1")
	hold := make(chan struct{})
	f.d.Local[img] = true
	f.d.Jobs[img] = &fake.Job{Hold: hold}
	m := spec.Migrate{Image: img}
	var wg sync.WaitGroup
	var waited sync.Once
	waitedCh := make(chan struct{})
	for _, svc := range []string{"server", "worker"} {
		wg.Go(func() {
			err := f.e.runMigrate(context.Background(), "shop", svc, 1, m, MigrateApply, nil, func(format string, a ...any) {
				if strings.HasPrefix(format, "waiting for another migration") {
					waited.Do(func() { close(waitedCh) })
				}
			})
			if err != nil {
				t.Error(err)
			}
		})
	}
	select {
	case <-waitedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("the second migration did not wait")
	}
	// The first one holds the lock from before its container exists.
	for deadline := time.Now().Add(5 * time.Second); len(f.migrateContainers()) == 0 && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	if running := len(f.migrateContainers()); running != 1 {
		t.Errorf("%d migrate containers at once", running)
	}
	close(hold)
	wg.Wait()
	if len(f.d.Ran) != 2 {
		t.Errorf("runs: %d", len(f.d.Ran))
	}
}

// A clowdrd killed during a migration leaves its container; recovery removes it before
// anything runs.
func TestRecoverRemovesMigrateContainers(t *testing.T) {
	f := newFixture(t)
	f.d.ByName["shop-server-r3-migrate"] = &fake.Container{Running: true, Config: runtime.ContainerConfig{
		Name: "shop-server-r3-migrate", Image: MigrateImage("shop", "server", "v1"),
		Labels: map[string]string{runtime.LabelManaged: "1", runtime.LabelProject: "shop", runtime.LabelService: "server", runtime.LabelRole: RoleMigrate},
	}}
	if err := f.e.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.migrateContainers(); len(got) > 0 {
		t.Errorf("left after recovery: %v", got)
	}
}

// GC removes the migrate images of old releases with their service images, and keeps those
// of the current and previous ones.
func TestGCRemovesOldMigrateImages(t *testing.T) {
	f := newFixture(t)
	for _, v := range []string{"v1", "v2", "v3"} {
		if _, err := f.deployMigrate(t, v, f.pushMigrate(v, 0), nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.e.GC(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.d.Local[MigrateImage("shop", "server", "v1")] {
		t.Error("the migrate image of r1 survived GC")
	}
	for _, v := range []string{"v2", "v3"} {
		if !f.d.Local[MigrateImage("shop", "server", v)] {
			t.Errorf("GC removed the migrate image of %s", v)
		}
	}
}

// A project rename retags the migrate images with the service images, so clowctl migrate and
// GC still find them, and a failed rename puts the old names back.
func TestRenameProjectMovesMigrateImages(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	rel, err := f.deployMigrate(t, "v1", f.pushMigrate("v1", 0), nil)
	if err != nil {
		t.Fatal(err)
	}
	f.sick[containerName("store", "server", rel.ID, 1)] = true
	f.sick["clowdr.local/store/server:v1"] = true
	if err := f.e.RenameProject(ctx, "shop", "store", "test", nil); !errors.Is(err, ErrHealth) {
		t.Fatalf("got %v, want a health failure", err)
	}
	if got, _ := f.st.Release("shop", "server", rel.ID); got.Migrate == nil || got.Migrate.Image != MigrateImage("shop", "server", "v1") {
		t.Fatalf("migrate after a failed rename: %+v", got.Migrate)
	}
	delete(f.sick, containerName("store", "server", rel.ID, 1))
	delete(f.sick, "clowdr.local/store/server:v1")

	if err := f.e.RenameProject(ctx, "shop", "store", "test", nil); err != nil {
		t.Fatal(err)
	}
	f.e.WaitDrains()
	got, err := f.st.Release("store", "server", rel.ID)
	if err != nil || got.Migrate == nil || got.Migrate.Image != MigrateImage("store", "server", "v1") {
		t.Fatalf("migrate after rename: %+v %v", got.Migrate, err)
	}
	if !f.d.Local[MigrateImage("store", "server", "v1")] {
		t.Error("the migrate image was not retagged")
	}
	if f.d.Local[MigrateImage("shop", "server", "v1")] {
		t.Error("the old migrate tag is left")
	}
	f.d.Jobs[MigrateImage("store", "server", "v1")] = &fake.Job{}
	if _, err := f.e.Migrate(ctx, MigrateRequest{Project: "store", Service: "server", Action: MigrateStatus}, nil); err != nil {
		t.Errorf("migrate after rename: %v", err)
	}
}

// Docker misses some OOM kills (OOMKilled stays false): a 137 exit still names the memory
// limit in the migrate result, which is where a migrate OOM surfaces.
func TestMigrateKilledWithoutOOMFlag(t *testing.T) {
	f := newFixture(t)
	m := f.pushMigrate("v1", 137)
	if _, err := f.deployMigrate(t, "v1", m, nil); !errors.Is(err, ErrMigrate) || !strings.Contains(err.Error(), "out of memory") || !strings.Contains(err.Error(), "137") {
		t.Fatalf("err = %v", err)
	}
}
