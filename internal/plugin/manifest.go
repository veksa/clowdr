// Package plugin runs server plugins (docs/plugin-host.md): an image the admin installs, run by
// clowdrd as a container with no network of its own, that serves HTTP on a unix socket. clowdrd
// passes it the requests of its routes and the project events it asked for, and nothing else.
// The protocol itself is pluginsdk's.
package plugin

import (
	"fmt"
	"slices"
	"strings"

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
	return nil
}

// CheckGrants refuses a capability clowdrd does not know.
func CheckGrants(grants []string) error {
	for _, g := range grants {
		if !slices.Contains(pluginsdk.Capabilities, g) {
			return fmt.Errorf("unknown capability %q (known: %s)", g, strings.Join(pluginsdk.Capabilities, ", "))
		}
	}
	return nil
}

// has tells whether the manifest asks for capability c.
func has(m pluginsdk.Manifest, c string) bool { return slices.Contains(m.Capabilities, c) }
