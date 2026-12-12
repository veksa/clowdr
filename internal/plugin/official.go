package plugin

import (
	"context"
	"encoding/json"
	"maps"
	"regexp"

	"github.com/veksa/clowdr/internal/runtime"
	"github.com/veksa/clowdr/internal/store"
	"github.com/veksa/clowdr/pluginsdk"
)

// clowdr's own plugins are built from plugins/<name> and released with it, as
// ghcr.io/veksa/clowdr-<name>:v<version>. clowdrd knows nothing else about them: what each asks for
// comes with its image (pluginsdk.LabelManifest), like for any other plugin. An installed one
// follows the version of clowdrd.

// OfficialRepo is where the images of the official plugins are published.
const OfficialRepo = "ghcr.io/veksa/clowdr-"

var releaseRe = regexp.MustCompile(`^\d+\.\d+\.\d+`)

// OfficialImage is the image of official plugin name for a clowdrd of version: the release's
// tag, or the version itself for a build of a working tree (a stand builds that image locally).
func OfficialImage(name, version string) string {
	tag := version
	if releaseRe.MatchString(version) {
		tag = "v" + version
	}
	return OfficialRepo + name + ":" + tag
}

// Official makes p an install of the official plugin of its name, for this clowdrd.
func (h *Host) Official(p store.Plugin) store.Plugin {
	p.Image = OfficialImage(p.Name, h.Version)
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

// followVersion upgrades the installed official plugins to the images of this clowdrd, at its
// start. One that does not come up on the new image keeps running the old one (Install puts it
// back) and is logged.
func (h *Host) followVersion(ctx context.Context, ps []store.Plugin) {
	for _, p := range ps {
		if !p.Official || h.Version == "" || p.Image == OfficialImage(p.Name, h.Version) {
			continue
		}
		// what the new version asks for comes with its image; an image without it keeps the
		// grants and memory of the old one
		next := h.Official(store.Plugin{Name: p.Name, Env: p.Env})
		if img, err := h.image(ctx, next.Image); err == nil {
			if _, ok := imageManifest(img); !ok {
				next.Grants, next.Memory, next.Reserve = p.Grants, p.Memory, p.Reserve
			}
		}
		if _, err := h.Install(ctx, next); err != nil {
			h.log().Error("official plugin not upgraded with clowdrd: it runs its old version", "plugin", p.Name, "image", p.Image, "err", err)
			continue
		}
		h.log().Info("official plugin upgraded with clowdrd", "plugin", p.Name, "image", next.Image)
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
	same := err == nil && old.Official == p.Official && (p.Official || old.Image == p.Image) && maps.Equal(old.Env, p.Env) &&
		(p.Memory == 0 || p.Memory == old.Memory) && (p.Reserve == 0 || p.Reserve == old.Reserve)
	if same {
		return nil
	}
	_, err = h.Install(ctx, p)
	return err
}
