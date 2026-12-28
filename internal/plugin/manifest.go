// Package plugin runs server plugins (docs/plugin-host.md): an image the admin installs, run by
// clowdrd as a container with no network of its own, that serves HTTP on a unix socket. clowdrd
// passes it the requests of its routes and the project events it asked for, and nothing else.
// The protocol itself is pluginsdk's.
package plugin

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/veksa/clowdr/internal/ingress"
	"github.com/veksa/clowdr/pluginsdk"
)

// checkManifest tells whether m is the manifest of the plugin installed as name with grants.
func checkManifest(m pluginsdk.Manifest, name string, grants []string) error {
	if m.Name != name {
		return fmt.Errorf("the image is plugin %q, not %q", m.Name, name)
	}
	if m.API != pluginsdk.API {
		return fmt.Errorf("plugin speaks protocol %d, this clowdrd speaks %d", m.API, pluginsdk.API)
	}
	if m.Version == "" {
		return fmt.Errorf("plugin %s has no version in its manifest", name)
	}
	var missing []string
	for _, c := range m.Capabilities {
		if !slices.Contains(pluginsdk.Capabilities, c) {
			return fmt.Errorf("plugin %s asks for unknown capability %q (this clowdrd knows %s)", name, c, strings.Join(pluginsdk.Capabilities, ", "))
		}
		if !slices.Contains(grants, c) {
			missing = append(missing, c)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("plugin %s asks for %s, which were not granted (--grant %s)", name, strings.Join(missing, ", "), strings.Join(m.Capabilities, ","))
	}
	if len(m.Mounts) > 0 && (!has(m, pluginsdk.CapMounts) || !has(m, pluginsdk.CapPublic)) {
		return fmt.Errorf("plugin %s has mounts but does not ask for %s and %s", name, pluginsdk.CapMounts, pluginsdk.CapPublic)
	}
	for _, mt := range m.Mounts {
		if err := checkMount(mt); err != nil {
			return fmt.Errorf("plugin %s: %w", name, err)
		}
	}
	return nil
}

var mountRe = regexp.MustCompile(`^/[a-z0-9][a-z0-9._-]{0,62}/$`)

// reservedMounts are the folders of clowdrd's own routes on the deploy host.
var reservedMounts = []string{"/v1/", "/v2/", "/x/", ingress.PluginRoutePrefix, "/sdk/", "/.well-known/", "/healthz/", "/api/"}

// checkMount refuses a mount that is not one folder at the root, or one of clowdrd's.
func checkMount(m string) error {
	if !mountRe.MatchString(m) {
		return fmt.Errorf("mount %q is not one folder at the root, such as /npm/", m)
	}
	if slices.Contains(reservedMounts, m) {
		return fmt.Errorf("mount %s is clowdrd's own", m)
	}
	return nil
}

// checkGrants refuses a capability clowdrd does not know.
func checkGrants(grants []string) error {
	for _, g := range grants {
		if !slices.Contains(pluginsdk.Capabilities, g) {
			return fmt.Errorf("unknown capability %q (known: %s)", g, strings.Join(pluginsdk.Capabilities, ", "))
		}
	}
	return nil
}

// has tells whether the manifest asks for capability c.
func has(m pluginsdk.Manifest, c string) bool { return slices.Contains(m.Capabilities, c) }
