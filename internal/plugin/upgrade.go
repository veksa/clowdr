package plugin

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/veksa/clowdr/internal/registry"
	"github.com/veksa/clowdr/pluginsdk"
)

// ErrUpToDate is an upgrade that finds nothing newer.
var ErrUpToDate = errors.New("up to date")

// Upgrade installs plugin name again from image, keeping its grants, environment and memory;
// grants adds capabilities its new version asks for. Without an image a plugin is upgraded from
// the reference it was installed from, pulled again (a moving tag); an official plugin follows
// clowdrd, so only the move to this clowdrd's version is tried again (it failed at start).
func (h *Host) Upgrade(ctx context.Context, name, image string, grants []string) (pluginsdk.Manifest, error) {
	old, err := h.Store.Plugin(name)
	if err != nil {
		return pluginsdk.Manifest{}, err
	}
	if old.Official {
		if image != "" {
			return pluginsdk.Manifest{}, fmt.Errorf("%s is an official plugin: it follows clowdrd's version (remove it to install another image under its name)", name)
		}
		if !h.outdated(old) {
			return pluginsdk.Manifest{}, fmt.Errorf("%s %s is this clowdrd's version: %w (upgrade clowdrd to upgrade it)", name, old.Version, ErrUpToDate)
		}
		return h.toVersion(ctx, old)
	}
	if image == "" {
		image = old.Image
		switch {
		case strings.Contains(image, "@"):
			return pluginsdk.Manifest{}, fmt.Errorf("%s is pinned to a digest (%s): give the new one with --image", name, image)
		case strings.HasPrefix(image, registry.ImagePrefix):
			return pluginsdk.Manifest{}, fmt.Errorf("%s was pushed to this server: upgrade it with --push <local image>", name)
		}
	}
	if !strings.HasPrefix(image, registry.ImagePrefix) {
		// a tag may have moved since the install: what the registry has now
		if err := h.Docker.ImagePull(ctx, image); err != nil {
			return pluginsdk.Manifest{}, fmt.Errorf("pull %s: %w", image, err)
		}
	}
	p := old
	p.Image = image
	for _, g := range grants {
		if !slices.Contains(p.Grants, g) {
			p.Grants = append(slices.Clone(p.Grants), g)
		}
	}
	if img, err := h.Docker.ImageInspect(ctx, image); err == nil && img.ID == old.ImageID && image == old.Image && len(p.Grants) == len(old.Grants) {
		return pluginsdk.Manifest{}, fmt.Errorf("%s runs %s already: %w", name, image, ErrUpToDate)
	}
	return h.Install(ctx, p)
}
