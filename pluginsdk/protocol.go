// Package pluginsdk is the protocol between clowdrd and a server plugin, and a small server for
// writing one in Go (docs/plugin-host.md). It uses the standard library only.
package pluginsdk

import "time"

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
	// CapAlerts: the alerts of the server (crashes, failing health checks, 5xx, disk and memory,
	// deploys, recoveries), each once in ten minutes, for a plugin that sends them somewhere.
	CapAlerts = "events:alerts"
	// CapEgress: a network with a way out; without it the container has only its loopback.
	CapEgress = "net:egress"
)

// Capabilities lists every capability, in the order they are shown.
var Capabilities = []string{CapPublic, CapProject, CapAdmin, CapProjects, CapAlerts, CapEgress}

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
	// EventAlert carries one alert of the server in Alert, to a plugin with CapAlerts.
	EventAlert = "alert"
)

// Alert is an event of the server worth telling someone about: a warning or an error, a deploy,
// a recovery. The same one comes again at most every ten minutes.
type Alert struct {
	Time    time.Time `json:"time"`
	Project string    `json:"project"` // "_platform" for the server itself
	Service string    `json:"service,omitempty"`
	// Kind is deploy, crash, oom, restart-loop, health, recovered, 5xx, disk, memory, nginx, …
	Kind     string `json:"kind"`
	Severity string `json:"severity"` // info, warn, error
	Message  string `json:"message"`
	// Detail is what goes with it, such as the last lines of a crashed container's log.
	Detail string `json:"detail,omitempty"`
}

// Event is the body of a POST to PathEvents.
type Event struct {
	Kind     string   `json:"kind"`
	Project  string   `json:"project,omitempty"`
	To       string   `json:"to,omitempty"`
	Projects []string `json:"projects,omitempty"`
	Alert    *Alert   `json:"alert,omitempty"`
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
