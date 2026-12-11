package deploy

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/veksa/clowdr/internal/config"
	"github.com/veksa/clowdr/internal/logs"
	"github.com/veksa/clowdr/internal/registry"
	"github.com/veksa/clowdr/internal/runtime"
	"github.com/veksa/clowdr/internal/spec"
	"github.com/veksa/clowdr/internal/store"
)

// Migrate actions: the value of CLOWDR_MIGRATE_ACTION in the migrate container.
const (
	MigrateApply  = "apply"
	MigrateStatus = "status"
)

// RoleMigrate labels one-off migrate containers (runtime.LabelRole).
const RoleMigrate = runtime.RoleMigrate

// ErrMigrate marks a migrate run that failed: a non-zero exit, a timeout or an OOM kill.
var ErrMigrate = errors.New("migration failed")

// nobody runs a migrate image whose USER is root: migrations need no privileges.
const nobody = "65534:65534"

// migrateTail is how many last lines of a failed migration go into the error.
const migrateTail = 20

// MigrateImage is where a service's migrate image lives in the registry: a path no service
// image can take, since service names have no '/'.
func MigrateImage(project, service, tag string) string {
	return registry.ImagePrefix + project + "/" + service + "/migrate:" + tag
}

func migrateContainer(project, service string, release uint64) string {
	// Service containers end in -r<n>-<i> with a number, so -migrate never meets one.
	return fmt.Sprintf("%s-%s-r%d-migrate", project, service, release)
}

// migrateLock serializes migrations of a project: its services usually share one database,
// and two migration runs against it at once can leave it half-migrated.
func (e *Engine) migrateLock(project string, progress Progress) func() {
	m, _ := e.migrates.LoadOrStore(project, &sync.Mutex{})
	mu := m.(*sync.Mutex)
	if !mu.TryLock() {
		progress("waiting for another migration of %s to finish", project)
		mu.Lock()
	}
	return mu.Unlock
}

// runMigrate runs the migrate image once next to the project's services and waits for it to
// exit. Its output, masked, goes to progress and the service's log; the container is removed
// in every case. A non-zero exit, a timeout or an OOM kill is an ErrMigrate with the last lines.
func (e *Engine) runMigrate(ctx context.Context, project, service string, release uint64, m spec.Migrate, action string, env []string, progress Progress) error {
	unlock := e.migrateLock(project, progress)
	defer unlock()
	m.Defaults()

	name := migrateContainer(project, service, release)
	bg := context.WithoutCancel(ctx)
	// A container of that name is a leftover: migrations of a project hold migrateLock.
	e.Docker.ContainerRemove(bg, name)

	user := m.User
	if user == "" {
		ii, err := e.Docker.ImageInspect(ctx, m.Image)
		if err != nil {
			return fmt.Errorf("migrate image %s: %w", m.Image, err)
		}
		if u := ii.Config.User; u == "" || u == "root" || u == "0" || strings.HasPrefix(u, "0:") || strings.HasPrefix(u, "root:") {
			user = nobody
		}
	}
	env = append(append([]string(nil), env...),
		"CLOWDR_MIGRATE_ACTION="+action,
		fmt.Sprintf("CLOWDR_RELEASE=%d", release),
	)
	if user == nobody {
		// nobody's home is /, which the read-only root does not let tools (npm, npx) write to.
		env = append(env, "HOME=/tmp")
	}
	secrets := logs.SecretValues(env)
	plat := e.Platform()
	id, err := e.Docker.ContainerCreate(ctx, runtime.ContainerConfig{
		Name:  name,
		Image: m.Image,
		Cmd:   m.Command,
		Env:   env,
		Labels: map[string]string{
			runtime.LabelManaged: "1",
			runtime.LabelProject: project,
			runtime.LabelService: service,
			runtime.LabelRelease: fmt.Sprint(release),
			runtime.LabelRole:    RoleMigrate,
			runtime.LabelMemory:  fmt.Sprint(m.Memory),
		},
		Memory:  m.Memory,
		Restart: "no",
		// The project's network, so it reaches what the service reaches; no alias, no ports, no
		// route: nothing can connect to it.
		Network:     NetworkName(project),
		Log:         &runtime.LogConfig{Type: "json-file", Config: map[string]string{"max-size": "10m", "max-file": "1"}},
		ReadOnly:    true,
		Tmpfs:       map[string]string{"/tmp": "rw,nosuid,nodev,size=64m,mode=1777"},
		Pids:        plat.Limits.Pids,
		NanoCPUs:    int64(plat.Limits.CPUs * 1e9),
		Hardened:    true,
		DropAllCaps: true,
		User:        user,
	})
	if err != nil {
		return fmt.Errorf("migrate: create %s: %w", name, err)
	}
	defer e.Docker.ContainerRemove(bg, id)

	rctx, cancel := context.WithTimeout(ctx, m.Timeout)
	defer cancel()
	start := time.Now()
	if err := e.Docker.ContainerStart(rctx, id); err != nil {
		return fmt.Errorf("migrate: start %s: %w", name, err)
	}
	progress("migrate (%s): %s", action, m.Image)

	var tail []string
	e.followMigrate(rctx, id, func(stderr bool, line string) {
		line = logs.Redact(line, secrets)
		progress("  | %s", line)
		if e.hooks.MigrateLog != nil {
			e.hooks.MigrateLog(project, service, release, stderr, line)
		}
		tail = append(tail, line)
		if len(tail) > migrateTail {
			tail = tail[1:]
		}
	})
	ci, err := e.waitExit(rctx, id)
	failed := func(why string) error {
		lines := ""
		if len(tail) > 0 {
			lines = "; last lines:\n  " + strings.Join(tail, "\n  ")
		}
		return fmt.Errorf("%w: %s%s", ErrMigrate, why, lines)
	}
	switch {
	case errors.Is(rctx.Err(), context.DeadlineExceeded):
		return failed(fmt.Sprintf("did not finish within %s, stopped", m.Timeout))
	case err != nil:
		return fmt.Errorf("migrate: %s: %w", name, err)
	case ci.State.OOMKilled:
		return failed("killed: out of memory (limit " + config.FormatBytes(m.Memory) + ", migrate.memory)")
	case ci.State.ExitCode == 137:
		// Docker misses some OOM kills (OOMKilled stays false when the cgroup is gone first).
		return failed("killed (exit code 137): out of memory (limit " + config.FormatBytes(m.Memory) + ", migrate.memory) or a SIGKILL")
	case ci.State.ExitCode != 0:
		return failed(fmt.Sprintf("exited with code %d", ci.State.ExitCode))
	}
	progress("migrate (%s) done in %s", action, time.Since(start).Round(100*time.Millisecond))
	return nil
}

// followMigrate streams the container's output until it exits or ctx ends.
func (e *Engine) followMigrate(ctx context.Context, id string, fn func(stderr bool, line string)) {
	rc, err := e.Docker.ContainerLogs(ctx, id, true, "", time.Time{})
	if err != nil {
		return
	}
	defer rc.Close()
	// Docker's log lines carry a timestamp first (the API asks for timestamps).
	runtime.Demux(rc, func(stderr bool, line string) {
		if _, rest, ok := strings.Cut(line, " "); ok && len(line) > 20 && line[4] == '-' {
			line = rest
		}
		fn(stderr, line)
	})
}

// waitExit polls until the container is no longer running: the log stream ends with it, but
// may also break on its own.
func (e *Engine) waitExit(ctx context.Context, id string) (runtime.ContainerInspect, error) {
	for {
		ci, err := e.Docker.ContainerInspect(ctx, id)
		if err != nil {
			return ci, err
		}
		if !ci.State.Running && !ci.State.Restarting && ci.State.Status != "created" {
			return ci, nil
		}
		select {
		case <-ctx.Done():
			return ci, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// MigrateRequest is a migrate run outside a deploy (clowctl migrate).
type MigrateRequest struct {
	Project, Service string
	Action           string // MigrateStatus | MigrateApply
	// Version picks the newest release of that version (a git commit, or its prefix of at
	// least 7 characters); empty = the current release.
	Version string
	Author  string
}

// Migrate runs a release's migrate image with an action, with the env the service has now.
// It returns the release whose image ran.
func (e *Engine) Migrate(ctx context.Context, req MigrateRequest, progress Progress) (store.Release, error) {
	if progress == nil {
		progress = func(string, ...any) {}
	}
	if req.Action != MigrateStatus && req.Action != MigrateApply {
		return store.Release{}, fmt.Errorf("unknown migrate action %q (status or apply)", req.Action)
	}
	g := e.gate(req.Project)
	g.RLock()
	defer g.RUnlock()
	svc, err := e.Store.Service(req.Project, req.Service)
	if err != nil {
		return store.Release{}, fmt.Errorf("service %s/%s: %w", req.Project, req.Service, err)
	}
	rel, err := e.migrateRelease(svc, req.Version)
	if err != nil {
		return store.Release{}, err
	}
	if err := CheckImage(req.Project, rel.Migrate.Image); err != nil {
		return rel, err
	}
	if _, err := e.Docker.ImageInspect(ctx, rel.Migrate.Image); err != nil {
		return rel, fmt.Errorf("migrate image %s is not on the server", rel.Migrate.Image)
	}
	if err := e.Docker.NetworkEnsure(ctx, NetworkName(req.Project), map[string]string{runtime.LabelManaged: "1", runtime.LabelProject: req.Project}); err != nil {
		return rel, fmt.Errorf("network: %w", err)
	}
	progress("r%d (%s): migrate %s", rel.ID, short(rel.Version), req.Action)
	env := e.containerEnv(req.Project, svc.Spec, svc.Env)
	err = e.runMigrate(ctx, req.Project, req.Service, rel.ID, *rel.Migrate, req.Action, env, progress)
	if req.Action == MigrateApply {
		msg := fmt.Sprintf("migrate apply of r%d %s by %s", rel.ID, short(rel.Version), req.Author)
		if err != nil {
			msg += " failed: " + firstLine(err.Error())
		}
		e.event(ctx, req.Project, req.Service, "migrate", err != nil, msg)
	}
	return rel, err
}

// migrateRelease picks the release whose migrate image a clowctl migrate runs.
func (e *Engine) migrateRelease(svc store.Service, version string) (store.Release, error) {
	if version == "" {
		rel, err := e.Store.Release(svc.Project, svc.Name, svc.Current)
		if err != nil {
			return rel, errors.New("service has no active release")
		}
		if rel.Migrate == nil {
			return rel, fmt.Errorf("r%d has no migrate image (deploy.yml had no migrate block when it was deployed)", rel.ID)
		}
		return rel, nil
	}
	if len(version) < 7 {
		return store.Release{}, errors.New("--commit needs at least 7 characters")
	}
	rels, err := e.Store.Releases(svc.Project, svc.Name)
	if err != nil {
		return store.Release{}, err
	}
	// Releases come newest first.
	for _, r := range rels {
		if r.Migrate == nil || r.ImageRemoved || !strings.HasPrefix(r.Version, version) {
			continue
		}
		return r, nil
	}
	return store.Release{}, fmt.Errorf("no release of %s with a migrate image still on the server", version)
}

func firstLine(s string) string {
	l, _, _ := strings.Cut(s, "\n")
	return l
}

// removeMigrateContainers removes migrate containers a killed clowdrd left behind; Recover
// calls it before anything runs, so none of them is in use.
func (e *Engine) removeMigrateContainers(ctx context.Context) {
	cs, err := e.Docker.Containers(ctx, runtime.LabelManaged, runtime.LabelRole+"="+RoleMigrate)
	if err != nil {
		e.Log.Warn("recover: list migrate containers", "err", err)
		return
	}
	for _, c := range cs {
		e.Log.Info("recover: removing a migrate container of an interrupted run", "container", c.Name())
		if err := e.Docker.ContainerRemove(ctx, c.ID); err != nil {
			e.Log.Warn("recover: remove migrate container", "container", c.Name(), "err", err)
		}
	}
}
