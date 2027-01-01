package deploy

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/veksa/clowdr/internal/ingress"
	"github.com/veksa/clowdr/internal/registry"
	"github.com/veksa/clowdr/internal/runtime"
	"github.com/veksa/clowdr/internal/spec"
	"github.com/veksa/clowdr/internal/store"
)

// RenameProject gives a project a new name without losing its history, tokens or images.
//
// Docker cannot rename what carries the old name for good (labels, the log tag, CLOWDR_PROJECT,
// the network), so every service gets new containers of its current release next to the old
// ones. Only when all of them are healthy does the state move, in one transaction, and nginx
// switch, in one reload. A failure before that leaves the old project serving as it was.
//
// Docker cannot rename a volume either, so each one is copied to its new name and the old one goes
// only after the switch. A service that mounts a volume is stopped for the copy: what it wrote
// afterwards would be lost. A project with addons is refused, as their containers and data are
// tied to the project name in ways a copy does not cover.
func (e *Engine) RenameProject(ctx context.Context, old, name, author string, progress Progress) error {
	if progress == nil {
		progress = func(string, ...any) {}
	}
	start := time.Now()
	e.renameM.Lock()
	defer e.renameM.Unlock()

	// Hold off every operation on this project and on the projects exposed to it: those have to
	// see the new name in their specs, and a deploy of one now would connect to the old network.
	all, err := e.Store.Services("")
	if err != nil {
		return err
	}
	gates := []string{old}
	for _, v := range all {
		if contains(v.Spec.ExposeTo, old) && !contains(gates, v.Project) {
			gates = append(gates, v.Project)
		}
	}
	for _, p := range gates {
		g := e.gate(p)
		g.Lock()
		defer g.Unlock()
	}

	svcs, current, vols, err := e.checkRename(ctx, old, name)
	if err != nil {
		return err
	}
	// A sleeping service moves awake: what follows starts, stops and restores running containers.
	for i, v := range svcs {
		if !v.Asleep {
			continue
		}
		progress("waking %s", v.Name)
		if err := e.wake(ctx, v, "rename"); err != nil {
			return err
		}
		svcs[i].Asleep = false
	}
	e.renames.Store(name, old)
	defer e.renames.Delete(name)

	r := &renaming{e: e, old: old, name: name, progress: progress, svcs: svcs, current: current,
		stopFirst: map[string]bool{}, containers: map[uint64][]string{}}
	if err := r.prepare(ctx, all, vols); err != nil {
		r.undo(ctx)
		return err
	}
	if err := r.switchOver(ctx); err != nil {
		return err
	}
	progress("traffic switched to %s", name)
	r.finish()
	e.event(ctx, name, "", "rename", false, fmt.Sprintf("renamed from %s by %s in %s", old, author, time.Since(start).Round(time.Second)))
	return nil
}

// renaming is one RenameProject on its way: what it made under the new name and what it stopped
// under the old one, all of which has to come back when it fails.
type renaming struct {
	e         *Engine
	old, name string
	progress  Progress
	svcs      []store.Service
	current   map[string]store.Release // by service name

	connected [][2]string // network, container
	tagged    []string
	started   []string
	stopped   []store.Release
	newVols   []string

	stopFirst  map[string]bool     // services whose old containers were stopped before the new ones
	containers map[uint64][]string // the new containers, by release
	warmed     bool                // nginx has the upstreams of the new name

	refs    map[string]string // images under their new names
	removed map[string]bool
	saved   map[uint64]store.Release
}

// undo brings the old project back as it was before prepare.
func (r *renaming) undo(ctx context.Context) {
	ctx = context.WithoutCancel(ctx)
	e, network := r.e, NetworkName(r.name)
	for _, c := range r.started {
		e.Docker.ContainerRemove(ctx, c)
	}
	// The old containers come back on their old volumes, which nothing has changed.
	for _, v := range r.newVols {
		if err := e.Docker.VolumeRemove(ctx, v); err != nil && !errors.Is(err, runtime.ErrNotFound) {
			e.Log.Warn("rename: remove new volume", "volume", v, "err", err)
		}
	}
	for _, rel := range r.stopped {
		r.progress("starting %s again", strings.Join(rel.Containers, ", "))
		for _, c := range rel.Containers {
			e.Docker.ContainerStart(ctx, c)
		}
	}
	for _, c := range r.connected {
		e.Docker.NetworkDisconnect(ctx, c[0], c[1])
	}
	e.Docker.NetworkDisconnect(ctx, network, NginxContainer)
	if err := e.Docker.NetworkRemove(ctx, network); err != nil {
		e.Log.Warn("remove network", "network", network, "err", err)
	}
	for _, ref := range r.tagged {
		e.Docker.ImageRemove(ctx, ref)
	}
}

// prepare brings the project up under its new name next to the old one: the network, the images,
// the volumes, the containers and nginx's upstreams. The state and the sites are not touched.
func (r *renaming) prepare(ctx context.Context, all []store.Service, vols []runtime.Volume) (err error) {
	e := r.e
	if err := e.connectNginx(ctx, r.name); err != nil {
		return err
	}
	if err := r.connectExposed(ctx, all); err != nil {
		return err
	}
	r.refs, r.removed, r.saved, err = e.retagImages(ctx, r.old, r.name, r.svcs, &r.tagged)
	if err != nil {
		return err
	}
	room, err := r.room(ctx)
	if err != nil {
		return err
	}
	if err := r.copyVolumes(ctx, vols); err != nil {
		return err
	}
	for _, v := range r.svcs {
		if rel, ok := r.current[v.Name]; ok {
			if err := r.start(ctx, v, rel, room); err != nil {
				return err
			}
		}
	}
	return r.warm(ctx)
}

// connectExposed joins the containers exposed to this project (a shared redis) to the new network
// without a restart: the new containers need them from their first second.
func (r *renaming) connectExposed(ctx context.Context, all []store.Service) error {
	e, network := r.e, NetworkName(r.name)
	for _, v := range all {
		if !contains(v.Spec.ExposeTo, r.old) || v.Current == 0 {
			continue
		}
		rel, err := e.Store.Release(v.Project, v.Name, v.Current)
		if err != nil {
			return err
		}
		for _, c := range rel.Containers {
			if err := e.Docker.NetworkConnect(ctx, network, c, []string{v.Project + "-" + v.Name}); err != nil {
				return fmt.Errorf("connect %s to %s: %w", c, network, err)
			}
			r.connected = append(r.connected, [2]string{network, c})
			r.progress("%s joined %s", c, network)
		}
	}
	return nil
}

// room is the memory for a second copy of the services next to the first.
type room struct {
	used, quota int64 // of the project; quota 0: no limit
	free        int64 // of the host; below 0: not known
}

func (r *renaming) room(ctx context.Context) (*room, error) {
	var m room
	if p, err := r.e.Store.Project(r.old); err == nil {
		m.quota = p.Memory
	}
	for _, v := range r.svcs {
		m.used += int64(v.Spec.Replicas) * v.Spec.Memory
	}
	free, err := r.e.freeMemory(ctx)
	m.free = free
	return &m, err
}

// take is whether need fits; it is counted when it does.
func (m *room) take(need int64) bool {
	if (m.quota > 0 && m.used+need > m.quota) || (m.free >= 0 && need > m.free) {
		return false
	}
	m.used += need
	if m.free >= 0 {
		m.free -= need
	}
	return true
}

// stop stops the old containers of a service before its new ones start.
func (r *renaming) stop(ctx context.Context, service string, rel store.Release) {
	r.stopFirst[service] = true
	r.stopped = append(r.stopped, rel)
	for _, c := range rel.Containers {
		r.e.Docker.ContainerStop(ctx, c, rel.Spec.StopGrace)
	}
}

// copyVolumes copies the volumes to their new names. Nothing may write to one meanwhile.
func (r *renaming) copyVolumes(ctx context.Context, vols []runtime.Volume) error {
	for _, v := range r.svcs {
		if rel, ok := r.current[v.Name]; ok && len(rel.Spec.Volumes) > 0 {
			r.progress("stopping %s: its volumes are copied while it is down", v.Name)
			r.stop(ctx, v.Name, rel)
		}
	}
	for _, v := range vols {
		to := VolumeName(r.name, strings.TrimPrefix(v.Name, r.old+"_"))
		r.newVols = append(r.newVols, to)
		if err := r.e.copyVolume(ctx, r.old, r.name, v.Name, to, r.progress); err != nil {
			return fmt.Errorf("copy volume %s: %w", v.Name, err)
		}
	}
	return nil
}

// start runs the current release of a service under the new name and waits until it is healthy:
// start-first where the quota and the host have room for a second copy, as in a deploy.
func (r *renaming) start(ctx context.Context, v store.Service, rel store.Release, room *room) error {
	e, s := r.e, rel.Spec
	// One stopped for its volumes is down already.
	if !r.stopFirst[v.Name] && (s.Switch == spec.SwitchStopFirst || !room.take(int64(len(rel.Containers))*s.Memory)) {
		r.progress("stop-first: stopping %s before starting it under the new name", v.Name)
		r.stop(ctx, v.Name, rel)
	}
	env := e.containerEnv(r.name, s, v.Env)
	for i := range rel.Containers {
		c := containerName(r.name, v.Name, rel.ID, i+1)
		if _, err := e.startContainer(ctx, r.name, s, rel.ID, i+1, c, r.refs[rel.Image], env); err != nil {
			return fmt.Errorf("start %s: %w", c, err)
		}
		r.started = append(r.started, c)
		r.containers[rel.ID] = append(r.containers[rel.ID], c)
		r.progress("started %s", c)
	}
	for i, c := range r.containers[rel.ID] {
		if err := e.waitHealthy(ctx, r.name, s, c, r.progress); err != nil {
			if tail := e.tail(ctx, r.name, v.Name, rel.ID, i+1, c, 20); tail != "" {
				r.progress("last log lines of %s:\n%s", c, tail)
			}
			return err
		}
	}
	return nil
}

// warm tells nginx of the new containers. The new name is a new upstream: it gets them in a config
// no site uses yet, so their names resolve before the switch; see ingress.RenderUpstreams.
func (r *renaming) warm(ctx context.Context) error {
	e := r.e
	var views []ingress.ServiceView
	for _, v := range r.svcs {
		if rel, ok := r.current[v.Name]; ok && v.Spec.Port != 0 && len(r.containers[rel.ID]) > 0 {
			views = append(views, ingress.ServiceView{Spec: v.Spec, Targets: targets(r.containers[rel.ID], v.Spec.Port)})
		}
	}
	if len(views) == 0 {
		return nil
	}
	e.renderM.Lock()
	err := e.Ingress.Apply(ctx, ingress.File{Path: ingress.ProjectFile(r.name), Content: ingress.RenderUpstreams(r.name, views)})
	e.renderM.Unlock()
	if err != nil {
		return fmt.Errorf("nginx: %w", err)
	}
	if err := e.settle(ctx); err != nil {
		e.dropFile(r.name)
		return err
	}
	r.warmed = true
	return nil
}

// switchOver moves the state first (the renderer reads it), then nginx; on nginx failure back to
// both. It undoes everything itself when it fails, unless the state could not go back: then the new
// containers are the only ones it names.
func (r *renaming) switchOver(ctx context.Context) error {
	e := r.e
	err := e.Store.RenameProject(r.old, r.name, func(rel *store.Release) { rel.Moved(r.refs, r.removed, r.containers[rel.ID]) })
	if err != nil {
		if r.warmed {
			e.dropFile(r.name)
		}
		r.undo(ctx)
		return err
	}
	err = e.switchProjectFile(ctx, r.old, r.name)
	if err == nil {
		return nil
	}
	ctx = context.WithoutCancel(ctx)
	if rerr := e.Store.RenameProject(r.name, r.old, func(rel *store.Release) {
		if s, ok := r.saved[rel.ID]; ok {
			rel.Restore(s)
		}
	}); rerr != nil {
		return errors.Join(err, rerr)
	}
	if rerr := e.Store.FinishRename(r.old); rerr != nil {
		e.Log.Warn("rename: reverted state", "err", rerr)
	}
	if rerr := e.switchProjectFile(ctx, r.name, r.old); rerr != nil {
		e.Log.Error("rename: restore nginx config", "project", r.old, "err", rerr)
	}
	r.undo(ctx)
	return err
}

// finish moves the history and removes the old containers once they have drained.
func (r *renaming) finish() {
	e := r.e
	// History is readable under the new name at once; what the old containers still say while
	// they drain is moved after them.
	if e.hooks.MoveLogs != nil {
		e.hooks.MoveLogs(r.old, r.name)
	}
	var wait time.Duration
	for _, v := range r.svcs {
		if rel, ok := r.current[v.Name]; ok && !r.stopFirst[v.Name] {
			wait = max(wait, rel.Spec.Drain)
		}
	}
	r.progress("draining the old containers for %s, then removing them", wait)
	e.drains.Add(1)
	go func() {
		defer e.drains.Done()
		time.Sleep(wait)
		e.finishRename(context.Background(), r.old, r.name)
	}()
}

// checkRename refuses a rename that would lose data or break something, before anything changed.
// It returns the project's services, their current releases by service name, and its volumes.
func (e *Engine) checkRename(ctx context.Context, old, name string) ([]store.Service, map[string]store.Release, []runtime.Volume, error) {
	fail := func(format string, args ...any) ([]store.Service, map[string]store.Release, []runtime.Volume, error) {
		return nil, nil, nil, fmt.Errorf(format, args...)
	}
	if !spec.ValidName(name) {
		return fail("invalid project name %q", name)
	}
	if spec.ReservedProject(name) {
		return fail("project name %s is reserved", name)
	}
	if name == old {
		return fail("the project is already called %s", name)
	}
	p, err := e.Store.Project(old)
	if err != nil {
		return fail("project %s: %w", old, err)
	}
	if p.RenamedFrom != "" {
		return fail("the rename from %s is still finishing: the old containers are draining", p.RenamedFrom)
	}
	// platform.yml would create the old project again on the next start of clowdrd.
	if p.Seeded {
		return fail("project %s comes from platform.yml: rename it there", old)
	}
	if _, err := e.Store.Project(name); err == nil {
		return fail("project %s already exists", name)
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, nil, nil, err
	}
	others, err := e.Store.Projects()
	if err != nil {
		return nil, nil, nil, err
	}
	for _, o := range others {
		if o.Name != old && spec.NamesClash(o.Name, name) {
			return fail("project name %s clashes with project %s: one must not start with the other followed by '-'", name, o.Name)
		}
		if o.RenamedFrom == name {
			return fail("project %s was renamed to %s a moment ago and its containers are still draining", name, o.Name)
		}
	}
	for _, ext := range e.Platform().External {
		if _, ok := ext.Share[old]; ok {
			return fail("platform.yml shares an external service with project %s: change it there first", old)
		}
	}

	svcs, err := e.Store.Services(old)
	if err != nil {
		return nil, nil, nil, err
	}
	current := map[string]store.Release{}
	for _, v := range svcs {
		if v.Stopped {
			return fail("service %s is stopped: start or remove it first", v.Name)
		}
		if len(v.Spec.Uses) > 0 {
			return fail("service %s uses addons (%s): their data and containers carry the project name", v.Name, strings.Join(v.Spec.Uses, ", "))
		}
		rels, err := e.Store.Releases(old, v.Name)
		if err != nil {
			return nil, nil, nil, err
		}
		for _, r := range rels {
			if r.Status == store.StatusDeploying {
				return fail("release r%d of %s is still deploying", r.ID, v.Name)
			}
			if r.ID == v.Current {
				current[v.Name] = r
			}
		}
	}

	addons, err := e.Docker.Containers(ctx, runtime.LabelProject+"="+old, runtime.LabelRole+"=addon")
	if err != nil {
		return nil, nil, nil, err
	}
	if len(addons) > 0 {
		return fail("project %s runs addons: remove them first if they are not needed", old)
	}
	vols, err := e.Docker.Volumes(ctx, runtime.LabelProject+"="+old)
	if err != nil {
		return nil, nil, nil, err
	}
	for _, v := range vols {
		if !strings.HasPrefix(v.Name, old+"_") {
			return fail("volume %s is labelled for project %s but is not named after it", v.Name, old)
		}
	}

	// Whatever carries the new name already belongs to a removed project or an interrupted rename.
	cs, err := e.Docker.Containers(ctx, runtime.LabelProject+"="+name)
	if err != nil {
		return nil, nil, nil, err
	}
	if len(cs) > 0 {
		return fail("containers labelled for project %s are on the host (%s): clowctl gc removes what an interrupted rename left", name, cs[0].Name())
	}
	left, err := e.Docker.Volumes(ctx, runtime.LabelProject+"="+name)
	if err != nil {
		return nil, nil, nil, err
	}
	for _, v := range left {
		// A partial copy of an interrupted rename: the original is intact, as the old volumes go
		// only after the switch, and that did not happen, or the new project would exist.
		if v.Labels[labelRenamedFrom] != old {
			return fail("volumes of a removed project %s are still on the host (%s)", name, v.Name)
		}
		if err := e.Docker.VolumeRemove(ctx, v.Name); err != nil {
			return fail("remove %s, left by an interrupted rename: %w", v.Name, err)
		}
	}
	return svcs, current, vols, nil
}

// labelRenamedFrom marks a volume copied by a rename with the project it came from.
const labelRenamedFrom = "clowdr.renamed-from"

// copyVolume copies a volume in a helper container, which runs the image of nginx: it is always on
// the host, and has a shell with cp. Refused up front when the disk cannot hold the copy, and the
// file count is compared after it.
func (e *Engine) copyVolume(ctx context.Context, old, name, from, to string, progress Progress) error {
	labels := map[string]string{runtime.LabelManaged: "1", runtime.LabelProject: name, labelRenamedFrom: old}
	if err := e.Docker.VolumeEnsure(ctx, to, labels); err != nil {
		return err
	}
	image := e.Platform().Nginx.Image
	if _, err := e.Docker.ImageInspect(ctx, image); err != nil {
		if err := e.Docker.ImagePull(ctx, image); err != nil {
			return fmt.Errorf("pull %s: %w", image, err)
		}
	}
	helper := "clowdr-rename-" + to
	id, err := e.Docker.ContainerCreate(ctx, runtime.ContainerConfig{
		Name:  helper,
		Image: image,
		Cmd:   []string{"sleep", "86400"},
		// As a service container, so `clowctl gc` removes one left by a clowdrd that died here.
		Labels: map[string]string{
			runtime.LabelManaged: "1", runtime.LabelProject: name, runtime.LabelRole: runtime.RoleService, runtime.LabelService: "rename-copy",
		},
		Restart: "no",
		Network: "none",
		Mounts: []runtime.Mount{
			{Type: "volume", Source: from, Target: "/from", ReadOnly: true},
			{Type: "volume", Source: to, Target: "/to"},
		},
	})
	if err != nil {
		return err
	}
	defer e.Docker.ContainerRemove(context.WithoutCancel(ctx), id)
	if err := e.Docker.ContainerStart(ctx, id); err != nil {
		return err
	}
	progress("copying volume %s to %s", from, to)
	out, code, err := e.Docker.Exec(ctx, id, []string{"sh", "-c", copyVolumeScript})
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("exit code %d: %s", code, strings.TrimSpace(out))
	}
	progress("copied %s: %s", from, strings.TrimSpace(out))
	return nil
}

const copyVolumeScript = `set -e
need=$(du -sk /from | cut -f1)
avail=$(df -Pk /to | awk 'NR==2 {print $4}')
if [ "$need" -ge "$avail" ]; then
	echo "not enough disk: the volume takes ${need}K, ${avail}K is free"
	exit 1
fi
cp -a /from/. /to/
files=$(find /from | wc -l)
if [ "$files" != "$(find /to | wc -l)" ]; then
	echo "the copy has a different number of files"
	exit 1
fi
echo "$((files - 1)) files, ${need}K"
`

// retagImages gives the project's pushed images their name under the new project: CheckImage
// and the registry look for them there. It returns the new reference of every image of the
// project, the ones no longer on the host, and the releases as they were, for a revert.
func (e *Engine) retagImages(ctx context.Context, old, name string, svcs []store.Service, tagged *[]string) (refs map[string]string, removed map[string]bool, saved map[uint64]store.Release, err error) {
	refs, removed, saved = map[string]string{}, map[string]bool{}, map[uint64]store.Release{}
	prefix := registry.ImagePrefix + old + "/"
	for _, v := range svcs {
		rels, err := e.Store.Releases(old, v.Name)
		if err != nil {
			return nil, nil, nil, err
		}
		for _, r := range rels {
			saved[r.ID] = r
			images := []string{r.Image}
			if r.Migrate != nil {
				images = append(images, r.Migrate.Image)
			}
			for _, img := range images {
				if _, seen := refs[img]; seen {
					continue
				}
				rest, ok := strings.CutPrefix(img, prefix)
				if !ok {
					refs[img] = img // pulled from a registry: the name does not change
					continue
				}
				ref := registry.ImagePrefix + name + "/" + rest
				refs[img] = ref
				if r.ImageRemoved {
					continue
				}
				if err := e.Docker.ImageTag(ctx, img, ref); err != nil {
					if errors.Is(err, runtime.ErrNotFound) {
						removed[img] = true
						continue
					}
					return nil, nil, nil, fmt.Errorf("tag %s: %w", img, err)
				}
				*tagged = append(*tagged, ref)
				e.Pushed(ref) // GC keeps it until the state knows about it
			}
		}
	}
	return refs, removed, saved, nil
}

// switchProjectFile replaces the project's nginx config in one reload: both files claim the same
// domains, so they must not be live together.
func (e *Engine) switchProjectFile(ctx context.Context, from, to string) error {
	e.renderM.Lock()
	defer e.renderM.Unlock()
	content, err := e.renderProject(to)
	if err != nil {
		return err
	}
	err = e.Ingress.Apply(ctx, ingress.File{Path: ingress.ProjectFile(to), Content: content}, ingress.File{Path: ingress.ProjectFile(from)})
	if err != nil {
		return err
	}
	if e.hooks.RoutesChanged != nil {
		e.hooks.RoutesChanged()
	}
	return nil
}

// dropFile removes conf.d/<project>.conf (the upstreams of a rename that did not happen).
func (e *Engine) dropFile(project string) {
	e.renderM.Lock()
	defer e.renderM.Unlock()
	if err := e.Ingress.Apply(context.Background(), ingress.File{Path: ingress.ProjectFile(project)}); err != nil {
		e.Log.Warn("rename: remove nginx upstreams", "project", project, "err", err)
	}
}

// finishRename removes what still carries the old name once traffic moved. It works from labels
// and state, not from memory: Recover runs it again for a clowdrd that stopped halfway.
func (e *Engine) finishRename(ctx context.Context, old, name string) {
	svcs, err := e.Store.Services("")
	if err != nil {
		e.Log.Error("rename: finish", "project", name, "err", err)
		return
	}
	grace := map[string]time.Duration{}
	for _, v := range svcs {
		if v.Project == name {
			grace[v.Name] = v.Spec.StopGrace
		}
	}
	cs, err := e.Docker.Containers(ctx, runtime.LabelProject+"="+old, runtime.LabelRole+"=service")
	if err != nil {
		e.Log.Error("rename: finish", "project", name, "err", err)
		return
	}
	for _, c := range cs {
		if err := e.Docker.ContainerStop(ctx, c.ID, grace[c.Labels[runtime.LabelService]]); err != nil {
			e.Log.Warn("rename: stop old container", "container", c.Name(), "err", err)
		}
		if err := e.Docker.ContainerRemove(ctx, c.ID); err != nil && !errors.Is(err, runtime.ErrNotFound) {
			e.Log.Warn("rename: remove old container", "container", c.Name(), "err", err)
		}
	}
	for _, v := range svcs {
		if !contains(v.Spec.ExposeTo, name) || v.Current == 0 {
			continue
		}
		if r, err := e.Store.Release(v.Project, v.Name, v.Current); err == nil {
			for _, c := range r.Containers {
				e.Docker.NetworkDisconnect(ctx, NetworkName(old), c)
			}
		}
	}
	e.Docker.NetworkDisconnect(ctx, NetworkName(old), NginxContainer)
	if err := e.Docker.NetworkRemove(ctx, NetworkName(old)); err != nil && !errors.Is(err, runtime.ErrNotFound) {
		e.Log.Warn("rename: remove old network", "network", NetworkName(old), "err", err)
	}
	// Their data is in the new volumes: the state moved only after the copies were complete.
	vols, err := e.Docker.Volumes(ctx, runtime.LabelProject+"="+old)
	if err != nil {
		e.Log.Warn("rename: list old volumes", "err", err)
	}
	for _, v := range vols {
		if err := e.Docker.VolumeRemove(ctx, v.Name); err != nil && !errors.Is(err, runtime.ErrNotFound) {
			e.Log.Warn("rename: remove old volume", "volume", v.Name, "err", err)
		}
	}
	if lister, ok := e.Docker.(interface {
		Images(ctx context.Context, reference string) ([]runtime.ImageSummary, error)
	}); ok {
		imgs, err := lister.Images(ctx, registry.ImagePrefix+old+"/*")
		if err != nil {
			e.Log.Warn("rename: list old images", "err", err)
		}
		// Migrate images: <project>/<service>/migrate.
		if more, err := lister.Images(ctx, registry.ImagePrefix+old+"/*/*"); err == nil {
			imgs = append(imgs, more...)
		}
		for _, img := range imgs {
			for _, tag := range img.RepoTags {
				if strings.HasPrefix(tag, registry.ImagePrefix+old+"/") {
					if err := e.Docker.ImageRemove(ctx, tag); err != nil {
						e.Log.Warn("rename: remove old tag", "image", tag, "err", err)
					}
				}
			}
		}
	}
	if e.hooks.MoveLogs != nil {
		e.hooks.MoveLogs(old, name)
	}
	if err := e.Store.FinishRename(name); err != nil {
		e.Log.Error("rename: finish", "project", name, "err", err)
	}
}
