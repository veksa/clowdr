// Package pluginsdk is the protocol between clowdrd and a server plugin, and a small server for
// writing one in Go (docs/plugin-host.md). It uses the standard library only.
package pluginsdk

// API is the version of the protocol.
const API = 1

// Capabilities a plugin asks for in its manifest and the admin grants at install.
const (
	// CapPublic: requests to https://deploy.<domain>/x/<plugin>/… and to the plugin routes of
	// projects' domains, with no token.
	CapPublic = "http:public"
	// CapProject: requests to /v1/projects/<project>/x/<plugin>/… with a token of that project
	// (or an admin token).
	CapProject = "http:project"
	// CapAdmin: requests to /v1/x/<plugin>/… with an admin token.
	CapAdmin = "http:admin"
	// CapProjects: the list of projects, and their renames and removals.
	CapProjects = "events:projects"
	// CapEgress: a network with a way out; without it the container has only its loopback.
	CapEgress = "net:egress"
)

// Capabilities lists every capability, in the order they are shown.
var Capabilities = []string{CapPublic, CapProject, CapAdmin, CapProjects, CapEgress}

// Manifest is what a plugin answers at GET /_clowdr/manifest.
type Manifest struct {
	Name         string   `json:"name"`
	Version      string   `json:"version"`
	API          int      `json:"api"`
	Description  string   `json:"description,omitempty"`
	Capabilities []string `json:"capabilities,omitempty"`
}

// Paths clowdrd calls on a plugin's socket, and the prefixes its routes arrive under.
const (
	PathManifest  = "/_clowdr/manifest"
	PathEvents    = "/_clowdr/events"
	PrefixPublic  = "/public"
	PrefixProject = "/projects/" // + <project>
	PrefixAdmin   = "/admin"
)

// Event kinds posted to PathEvents of a plugin with CapProjects.
const (
	// EventProjects carries every project: when the plugin starts and every hour.
	EventProjects = "projects"
	// EventProjectRenamed: Project is the old name, To the new one.
	EventProjectRenamed = "project.renamed"
	// EventProjectRemoved: Project was removed with everything it had.
	EventProjectRemoved = "project.removed"
)

// Event is the body of a POST to PathEvents.
type Event struct {
	Kind     string   `json:"kind"`
	Project  string   `json:"project,omitempty"`
	To       string   `json:"to,omitempty"`
	Projects []string `json:"projects,omitempty"`
}

// Route kinds, the value of HeaderRoute.
const (
	RoutePublic  = "public"
	RouteProject = "project"
	RouteAdmin   = "admin"
)

// Headers clowdrd sets on a request it passes to a plugin, after dropping any X-Clowdr-* the
// client sent.
const (
	HeaderRoute   = "X-Clowdr-Route"
	HeaderProject = "X-Clowdr-Project"
	HeaderEnv     = "X-Clowdr-Env"
	HeaderAdmin   = "X-Clowdr-Admin"
	// HeaderPrefix is the path in front of the plugin's own as the client sees it ("/x/ota",
	// "/_ota").
	HeaderPrefix = "X-Forwarded-Prefix"
)

// Environment of a plugin's container.
const (
	EnvPlugin = "CLOWDR_PLUGIN"
	EnvSocket = "CLOWDR_SOCKET"
	EnvData   = "CLOWDR_DATA"
)
