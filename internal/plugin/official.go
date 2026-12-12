package plugin

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"

	"github.com/veksa/clowdr/internal/runtime"
	"github.com/veksa/clowdr/internal/store"
	"github.com/veksa/clowdr/pluginsdk"
)

// clowdr's own plugins are released with clowdrd and built into images on the server (build.go). What each asks for comes with its image
// (pluginsdk.LabelManifest), like for any other plugin. An installed one follows the version of
// clowdrd.

var releaseRe = regexp.MustCompile(`^\d+\.\d+\.\d+`)

// officialImage is the image of official plugin name with tag.
func officialImage(name, tag string) string { return officialRepo + name + ":" + tag }

// Official makes p an install of the official plugin of its name, for this clowdrd.
func (h *Host) Official(p store.Plugin) store.Plugin {
	p.Image = officialImage(p.Name, h.officialTag(p.Name))
	p.Official = true
	return p
}

// imageManifest is the manifest an image carries in its label, if any.
func imageManifest(img runtime.ImageInspect) (pluginsdk.Manifest, bool) {
	var m pluginsdk.Manifest
	raw := img.Config.Labels[pluginsdk.LabelManifest]
	if raw == "" || json.Unmarshal([]byte(raw), &m) != nil {
		return m, false
	}
	return m, true
}

// fillFromImage completes an install from the manifest in the image's label: the memory it
// asks for when the admin gave none, and, for an official plugin, the capabilities it asks
// for when the admin granted none (clowdr's own image is trusted to ask for what it needs).
func fillFromImage(p store.Plugin, img runtime.ImageInspect) store.Plugin {
	m, ok := imageManifest(img)
	if !ok {
		return p
	}
	if p.Memory == 0 {
		p.Memory = m.Memory
		if p.Reserve == 0 {
			p.Reserve = m.Reserve
		}
	}
	if p.Official && len(p.Grants) == 0 {
		p.Grants = m.Capabilities
	}
	return p
}

// outdated reports whether official plugin p runs another version than this clowdrd's.
func (h *Host) outdated(p store.Plugin) bool {
	return p.Official && h.Version != "" && p.Image != officialImage(p.Name, h.officialTag(p.Name))
}

// followVersion upgrades the installed official plugins to the images of this clowdrd, at its
// start and then every hour until they are. One whose binary cannot be downloaded, or that does
// not come up on the new image, keeps running the old one (Install puts it back), is logged and
// shows in platform status.
func (h *Host) followVersion(ctx context.Context, ps []store.Plugin) {
	for _, p := range ps {
		if !h.outdated(p) {
			continue
		}
		tag := h.officialTag(p.Name)
		h.mu.Lock()
		failed := h.failedTag[p.Name] == tag
		h.mu.Unlock()
		if failed {
			continue
		}
		if _, err := h.toVersion(ctx, p); err != nil {
			h.log().Error("official plugin not upgraded with clowdrd: it runs its old version until clowdrd restarts or clowctl plugin upgrade", "plugin", p.Name, "image", p.Image, "err", err)
			h.alert(ctx, fmt.Sprintf("plugin %s was not upgraded to %s with clowdrd and runs its old version: %v (clowctl plugin upgrade %s tries again)", p.Name, tag, err, p.Name))
			h.mu.Lock()
			if h.failedTag == nil {
				h.failedTag = map[string]string{}
			}
			h.failedTag[p.Name] = tag
			h.mu.Unlock()
		}
	}
}

// toVersion moves official plugin p to this clowdrd's version.
func (h *Host) toVersion(ctx context.Context, p store.Plugin) (pluginsdk.Manifest, error) {
	// what the new version asks for comes with its image; an image without it keeps the grants
	// and memory of the old one
	next := h.Official(store.Plugin{Name: p.Name, Env: p.Env})
	next.Memory, next.Reserve = h.adminMemory(ctx, p)
	if img, err := h.image(ctx, next.Image); err == nil {
		if _, ok := imageManifest(img); !ok {
			next.Grants, next.Memory, next.Reserve = p.Grants, p.Memory, p.Reserve
		}
	}
	m, err := h.Install(ctx, next)
	if err != nil {
		return m, err
	}
	h.mu.Lock()
	delete(h.failedTag, p.Name)
	h.mu.Unlock()
	h.log().Info("official plugin upgraded with clowdrd", "plugin", p.Name, "image", next.Image)
	return m, nil
}

// adminMemory is the memory and reserve of plugin p the admin chose (--memory, --reserve), which
// an upgrade keeps; 0 is the one the plugin's image asks for, which the new version may change.
// A memory that differs from what p's image asks for is the admin's, with the reserve that went
// with it (none: the whole limit counts); else a reserve that differs is. Without p's image both
// are kept.
func (h *Host) adminMemory(ctx context.Context, p store.Plugin) (memory, reserve int64) {
	img, err := h.Docker.ImageInspect(ctx, p.ImageID)
	if err != nil {
		return p.Memory, p.Reserve
	}
	m, ok := imageManifest(img)
	if !ok {
		return p.Memory, p.Reserve
	}
	if p.Memory != m.Memory {
		return p.Memory, p.Reserve
	}
	if p.Reserve != m.Reserve {
		return 0, p.Reserve
	}
	return 0, 0
}

// sameSet reports whether a and b hold the same strings, in any order.
func sameSet(a, b []string) bool {
	return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
}

// removeImage removes the image plugin p ran, once it runs another or none: it would stay on
// the disk otherwise (an official one is built again by a rollback, another pulled again).
// One that something else still uses stays.
func (h *Host) removeImage(ctx context.Context, p store.Plugin) {
	ref := p.Image
	if _, ok := official(ref); !ok {
		ref = cmp.Or(p.ImageID, p.Image)
	}
	if err := h.Docker.ImageRemove(ctx, ref); err != nil && !errors.Is(err, runtime.ErrNotFound) {
		h.log().Info("plugin: an old image stays", "image", ref, "err", err)
	}
}

// Ensure makes sure plugin p is installed as declared (platform.yml plugins): nothing happens
// when it is, from the same image (an official one at any version: it follows clowdrd) with the
// same env; otherwise it is installed again.
func (h *Host) Ensure(ctx context.Context, p store.Plugin) error {
	if p.Image == "" {
		p = h.Official(p)
	}
	old, err := h.Store.Plugin(p.Name)
	// an official plugin's grants come with its image; another's are what install: lists
	same := err == nil && old.Official == p.Official && (p.Official || old.Image == p.Image && sameSet(old.Grants, p.Grants)) && maps.Equal(old.Env, p.Env) &&
		(p.Memory == 0 || p.Memory == old.Memory) && (p.Reserve == 0 || p.Reserve == old.Reserve)
	if same {
		return nil
	}
	if _, err = h.Install(ctx, p); err != nil {
		h.alert(ctx, fmt.Sprintf("plugin %s did not install as platform.yml declares it: %v", p.Name, err))
	}
	return err
}
