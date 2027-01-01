// Package pluginsdk is the protocol between clowdrd and a server plugin, and a small server for
// writing one in Go (docs/plugin-dev.md). It uses the standard library only.
package pluginsdk

import (
	"errors"
	"fmt"
	"time"
	"unicode/utf8"
)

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
	// CapMounts: the folders of Manifest.Mounts at the root of the deploy host
	// (https://deploy.<domain>/npm/…), to the public routes, with the path as is.
	CapMounts = "http:mounts"
	// CapProjects: the list of projects, and their renames and removals.
	CapProjects = "events:projects"
	// CapNotifyDeliver: the plugin delivers notifications somewhere (a chat, email): it gets the
	// server's alerts and what other plugins send with CapNotifySend.
	CapNotifyDeliver = "notify:deliver"
	// CapNotifySend: the plugin may send notifications through clowdrd to the plugins that
	// deliver them (a daily report), without knowing which ones are installed.
	CapNotifySend = "notify:send"
	// CapEgress: a network with a way out; without it the container has only its loopback.
	CapEgress = "net:egress"
)

// Capabilities lists every capability, in the order they are shown.
var Capabilities = []string{CapPublic, CapProject, CapAdmin, CapMounts, CapProjects, CapNotifyDeliver, CapNotifySend, CapDeploy, CapCLI, CapSites, CapLogsRead, CapLogsWrite, CapEgress}

// Manifest is what a plugin answers at GET /_clowdr/manifest, and what its binary prints when
// run with the single argument "manifest" (how a build puts it into the image's label).
type Manifest struct {
	Name         string   `json:"name"`
	Version      string   `json:"version"`
	API          int      `json:"api"`
	Description  string   `json:"description,omitempty"`
	Capabilities []string `json:"capabilities,omitempty"`
	// Memory is the memory limit the plugin needs, in bytes, unless the admin gives another.
	Memory int64 `json:"memory,omitempty"`
	// Reserve is what the plugin takes as a rule, in bytes: what counts against the server when
	// a deploy checks for room, while Memory caps its peaks. 0 counts Memory.
	Reserve int64 `json:"reserve,omitempty"`
	// OnDemand says the plugin does nothing between calls: clowdrd stops its container when no
	// call came for a while and starts it on the next one (in a fraction of a second).
	OnDemand bool `json:"on_demand,omitempty"`
	// Status says the plugin answers PathStatus with what is wrong with it.
	Status bool `json:"status,omitempty"`
	// Mounts are folders at the root of the deploy host the plugin serves (CapMounts), such as
	// "/npm/": a request to /npm/a reaches its public routes as /npm/a. No two plugins share one,
	// and clowdrd's own paths (/v1/, /v2/, /x/, …) are not to be had.
	Mounts []string `json:"mounts,omitempty"`
}

// LabelManifest is the image label that carries the manifest, so clowdrd and clowctl know what a
// plugin asks for before running it.
const LabelManifest = "io.clowdr.plugin.manifest"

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
	// EventNotify carries one notification in Notify, to a plugin with CapNotifyDeliver.
	EventNotify = "notify"
)

// Notification is something to tell people: an alert of the server, or what a plugin sends.
type Notification struct {
	Time time.Time `json:"time"`
	// Project it is about; "_platform" for the server itself.
	Project string `json:"project"`
	Service string `json:"service,omitempty"`
	// Source is "clowdrd" for the server's alerts, else the plugin that sent it.
	Source string `json:"source"`
	// Kind says what it is: for an alert deploy, crash, oom, restart-loop, health, recovered, 5xx,
	// disk, memory, nginx; for a plugin its own word ("digest").
	Kind     string `json:"kind"`
	Severity string `json:"severity"` // info, warn, error
	Title    string `json:"title,omitempty"`
	Text     string `json:"text"`
	// Detail goes after the text, such as the last lines of a crashed container's log.
	Detail string `json:"detail,omitempty"`
}

// Bounds of a notification a plugin sends.
const (
	MaxNotifyTitle = 200
	MaxNotifyText  = 4000
)

// SentBy checks n as plugin sent it at now and sets what the plugin does not choose: Source and
// Time. It needs a text or a title and one of the three severities (info when none), and is cut
// to MaxNotifyTitle and MaxNotifyText.
func (n *Notification) SentBy(plugin string, now time.Time) error {
	if n.Text == "" && n.Title == "" {
		return errors.New("a notification needs a text or a title")
	}
	switch n.Severity {
	case "":
		n.Severity = "info"
	case "info", "warn", "error":
	default:
		return fmt.Errorf("severity %q: info, warn or error", n.Severity)
	}
	n.Source, n.Time = plugin, now.UTC()
	n.Title = truncate(n.Title, MaxNotifyTitle)
	n.Text = truncate(n.Text, MaxNotifyText)
	n.Detail = truncate(n.Detail, MaxNotifyText)
	return nil
}

// truncate cuts s to at most n bytes, on a rune boundary.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

// SourceServer is the Source of the server's own alerts. The same alert comes again at most every
// ten minutes.
const SourceServer = "clowdrd"

// Event is the body of a POST to PathEvents.
type Event struct {
	Kind     string        `json:"kind"`
	Project  string        `json:"project,omitempty"`
	To       string        `json:"to,omitempty"`
	Projects []string      `json:"projects,omitempty"`
	Notify   *Notification `json:"notify,omitempty"`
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
	// "/_ota"; empty on a mount).
	HeaderPrefix = "X-Forwarded-Prefix"
	// HeaderPrincipal names the clowdr token of a project or admin request ("admin:<id>",
	// "shop/prod:<id>"), for the plugin's own audit log.
	HeaderPrincipal = "X-Clowdr-Principal"
)

// Environment of a plugin's container.
const (
	EnvPlugin = "CLOWDR_PLUGIN"
	EnvSocket = "CLOWDR_SOCKET"
	EnvData   = "CLOWDR_DATA"
	// DefaultDataDir is where the plugin's volume is mounted, and what DataDir answers without EnvData.
	DefaultDataDir = "/data"
	// EnvConfig is the plugin's install.<name>.config of platform.yml, as JSON ("" without).
	EnvConfig = "CLOWDR_CONFIG"
	// EnvDomain is the server's domain (platform.yml domain): deploy.<domain> is its deploy host.
	EnvDomain = "CLOWDR_DOMAIN"
	// EnvHost is the socket of clowdrd's API for this plugin (Host), next to its own.
	EnvHost = "CLOWDR_HOST"
)

// Paths of the host API, which a plugin calls on EnvHost. clowdrd knows the caller by the socket
// and answers 403 for what it was not granted.
const (
	// HostNotify takes a Notification (CapNotifySend) and passes it to the plugins with
	// CapNotifyDeliver; Source is set to the caller.
	HostNotify = "/v1/notify"
	// HostFetch takes {"url": "https://<domain of a project>/<path>"} (CapSites) and answers
	// with what the server's nginx answers to a GET of it: the status, the headers and the body.
	// Redirects are not followed.
	HostFetch = "/v1/fetch"
)
