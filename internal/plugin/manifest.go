// Package plugin runs server plugins (docs/plugin-host.md): an image the admin installs, run by
// clowdrd as a container with no network of its own, that serves HTTP on a unix socket. clowdrd
// passes it the requests of its routes and the project events it asked for, and nothing else.
package plugin

import (
	"fmt"
	"slices"
	"strings"
)

// API is the version of the protocol between clowdrd and a plugin.
const API = 1

// Capabilities a plugin asks for in its manifest and the admin grants at install.
const (
	// CapPublic: requests to https://deploy.<domain>/x/<plugin>/…, with no token.
	CapPublic = "http:public"
	// CapProject: requests to /v1/projects/<project>/x/<plugin>/… with a token of that project
	// (or an admin token).
	CapProject = "http:project"
	// CapAdmin: requests to /v1/x/<plugin>/… with an admin token.
	CapAdmin = "http:admin"
	// CapProjects: the list of projects, and their renames and removals.
	CapProjects = "events:projects"
	// CapEgress: a network with a way out (to fetch, to send mail); without it the container
	// has only its loopback.
	CapEgress = "net:egress"
)

// Capabilities lists every capability, in the order they are shown.
var Capabilities = []string{CapPublic, CapProject, CapAdmin, CapProjects, CapEgress}

// Manifest is what a plugin says about itself at GET /_clowdr/manifest.
type Manifest struct {
	Name         string   `json:"name"`
	Version      string   `json:"version"`
	API          int      `json:"api"`
	Description  string   `json:"description,omitempty"`
	Capabilities []string `json:"capabilities,omitempty"`
}

// Check tells whether m is the manifest of the plugin installed as name with grants.
func (m Manifest) Check(name string, grants []string) error {
	if m.Name != name {
		return fmt.Errorf("the image is plugin %q, not %q", m.Name, name)
	}
	if m.API != API {
		return fmt.Errorf("plugin speaks protocol %d, this clowdrd speaks %d", m.API, API)
	}
	if m.Version == "" {
		return fmt.Errorf("plugin %s has no version in its manifest", name)
	}
	var missing []string
	for _, c := range m.Capabilities {
		if !slices.Contains(Capabilities, c) {
			return fmt.Errorf("plugin %s asks for unknown capability %q (this clowdrd knows %s)", name, c, strings.Join(Capabilities, ", "))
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

// Has tells whether the manifest asks for capability c.
func (m Manifest) Has(c string) bool { return slices.Contains(m.Capabilities, c) }

// CheckGrants refuses a capability clowdrd does not know.
func CheckGrants(grants []string) error {
	for _, g := range grants {
		if !slices.Contains(Capabilities, g) {
			return fmt.Errorf("unknown capability %q (known: %s)", g, strings.Join(Capabilities, ", "))
		}
	}
	return nil
}
