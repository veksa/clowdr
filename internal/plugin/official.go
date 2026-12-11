package plugin

import (
	"context"
	"maps"
	"regexp"
	"slices"

	"github.com/veksa/clowdr/internal/store"
	"github.com/veksa/clowdr/pluginsdk"
)

// The official plugins: built from plugins/<name> of clowdr and released with it, as
// ghcr.io/veksa/clowdr-<name>:v<version>. clowdrd knows only their names, what they need and
// how much memory they get; an installed one follows the version of clowdrd.
var official = map[string]struct {
	grants []string
	memory int64
}{
	"telegram": {grants: []string{pluginsdk.CapAlerts, pluginsdk.CapEgress}, memory: 16 << 20},
}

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

// IsOfficial reports whether name is an official plugin.
func IsOfficial(name string) bool { _, ok := official[name]; return ok }

// Official fills in an install of an official plugin: its image for this clowdrd, and its
// grants and memory unless the admin gave them.
func (h *Host) Official(p store.Plugin) store.Plugin {
	o := official[p.Name]
	p.Image = OfficialImage(p.Name, h.Version)
	p.Official = true
	if len(p.Grants) == 0 {
		p.Grants = slices.Clone(o.grants)
	}
	if p.Memory == 0 {
		p.Memory = o.memory
	}
	return p
}

// followVersion upgrades the installed official plugins to the images of this clowdrd, at its
// start. One that does not come up on the new image keeps running the old one (Install puts it
// back) and is logged.
func (h *Host) followVersion(ctx context.Context, ps []store.Plugin) {
	for _, p := range ps {
		if !p.Official || !IsOfficial(p.Name) || p.Image == OfficialImage(p.Name, h.Version) || h.Version == "" {
			continue
		}
		if _, err := h.Install(ctx, h.Official(p)); err != nil {
			h.log().Error("official plugin not upgraded with clowdrd: it runs its old version", "plugin", p.Name, "image", p.Image, "err", err)
			continue
		}
		h.log().Info("official plugin upgraded with clowdrd", "plugin", p.Name, "image", OfficialImage(p.Name, h.Version))
	}
}

// Adopt makes sure official plugin name is installed with env: what a setting that moved out of
// clowdrd into the plugin (platform.yml notify.telegram) asks for. Nothing happens when it is
// installed with that env; an install that fails is returned, the server runs on without it.
func (h *Host) Adopt(ctx context.Context, name string, env map[string]string) error {
	p, err := h.Store.Plugin(name)
	if err == nil && maps.Equal(p.Env, env) {
		return nil
	}
	if err == nil && !p.Official {
		return nil // the admin installed a plugin of that name of their own
	}
	p = h.Official(store.Plugin{Name: name, Env: env, Grants: p.Grants, Memory: p.Memory})
	_, err = h.Install(ctx, p)
	return err
}

// OfficialNames lists the official plugins.
func OfficialNames() []string { return slices.Sorted(maps.Keys(official)) }
