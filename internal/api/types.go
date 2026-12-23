// Package api is the HTTP API between clowctl and clowdrd. Types here are shared by the
// server and the client.
package api

import (
	"time"

	"github.com/veksa/clowdr/internal/spec"
	"github.com/veksa/clowdr/internal/store"
)

type DeployRequest struct {
	Spec spec.Service `json:"spec"`
	// Tag is the tag pushed to the built-in registry (<project>/<service>:<tag>).
	Tag string `json:"tag,omitempty"`
	// Image is an external image reference, pulled by the server. Excludes Tag.
	Image   string `json:"image,omitempty"`
	Version string `json:"version,omitempty"`
	Author  string `json:"author,omitempty"`
	// AllowOutdated is recorded in the release: the client skipped its check of locked private
	// packages. Sent only to servers with FeatureAllowOutdated (older ones refuse unknown fields).
	AllowOutdated bool `json:"allow_outdated,omitempty"`
	// NoHooks skips the live hooks of the plugins (clowctl --no-hooks). Sent only to servers
	// with FeaturePluginHost.
	NoHooks bool `json:"no_hooks,omitempty"`
	// Migrate runs the service's migrate image, pushed as <project>/<service>/migrate:<MigrateTag>,
	// before the new release starts. Its Image is set by the server. Sent only to servers with
	// FeatureMigrate.
	Migrate    *spec.Migrate `json:"migrate,omitempty"`
	MigrateTag string        `json:"migrate_tag,omitempty"`
}

// MigrateRequest runs a deployed release's migrate image (clowctl migrate).
type MigrateRequest struct {
	Action string `json:"action"` // status | apply
	// Version picks the newest release of that git commit (7+ characters); empty = current.
	Version string `json:"version,omitempty"`
	Author  string `json:"author,omitempty"`
}

// Features a server may list in Version.Features.
const (
	// FeatureNPM is the npm registry served by clowdrd's core (0.4.0 to 0.9.x): since 0.10.0
	// the npm plugin serves it, at the same URLs.
	FeatureNPM           = "npm"
	FeatureAllowOutdated = "allow-outdated"
	// FeatureMigrate is the migrate step of a deploy and clowctl migrate (clowdrd 0.7.0).
	FeatureMigrate = "migrate"
	// FeatureIndexNow is nginx serving a service's IndexNow key file, spec.Service.IndexNowKey
	// (clowdrd 0.9.0).
	FeatureIndexNow = "indexnow"
	// FeatureAnalytics is product analytics served by clowdrd's core (to 0.9.x), at
	// /v1/projects/{project}/analytics: since 0.10.0 the analytics plugin serves it at
	// /v1/projects/{project}/x/analytics.
	FeatureAnalytics = "analytics"
	// FeaturePluginHost is the server plugin host: /v1/plugins and /x/, the plugins block of a
	// spec with the deploy hooks, and clowctl <plugin> (clowdrd 0.10.0).
	FeaturePluginHost = "plugin-host"
	// FeatureSleep is spec.Service.SleepAfter (clowdrd 0.11.0).
	FeatureSleep = "sleep"
)

type RollbackRequest struct {
	To     uint64 `json:"to,omitempty"`
	Author string `json:"author,omitempty"`
	// NoHooks skips the live hooks of the plugins (clowctl --no-hooks). Sent only to servers
	// with FeaturePluginHost.
	NoHooks bool `json:"no_hooks,omitempty"`
}

type RestartRequest struct {
	Author string `json:"author,omitempty"`
}

type ApplyRequest struct {
	Services []spec.Service `json:"services"`
	Author   string         `json:"author,omitempty"`
}

// Event is one line of a streamed response (NDJSON). The last line has Done set.
type Event struct {
	Time    time.Time      `json:"time"`
	Message string         `json:"msg,omitempty"`
	Error   string         `json:"error,omitempty"`
	Release *store.Release `json:"release,omitempty"`
	Done    bool           `json:"done,omitempty"`
}

type RenameProjectRequest struct {
	Name string `json:"name"`
}

type ProjectRequest struct {
	Name       string   `json:"name"`
	Domains    []string `json:"domains"`
	Addons     []string `json:"addons,omitempty"`
	Memory     int64    `json:"memory,omitempty"`
	NginxExtra bool     `json:"nginx_extra,omitempty"`
	// AdoptVolumes lets a new project take over the volumes of a removed one of the same name.
	AdoptVolumes bool `json:"adopt_volumes,omitempty"`
}

type TokenRequest struct {
	Project string `json:"project,omitempty"`
	Env     string `json:"env,omitempty"`
	Name    string `json:"name,omitempty"`
	Admin   bool   `json:"admin,omitempty"`
}

type TokenResponse struct {
	Token string      `json:"token"` // shown once
	Info  store.Token `json:"info"`
}

type EnvRequest struct {
	Set   map[string]string `json:"set,omitempty"`
	Unset []string          `json:"unset,omitempty"`
}

type ServiceStatus struct {
	Name       string            `json:"name"`
	Stopped    bool              `json:"stopped,omitempty"`
	Sleeping   bool              `json:"sleeping,omitempty"` // until its next request (spec.Service.SleepAfter)
	Replicas   int               `json:"replicas"`
	Memory     int64             `json:"memory,omitempty"`
	Domains    []string          `json:"domains,omitempty"`
	Release    *store.Release    `json:"release,omitempty"`
	Containers []ContainerStatus `json:"containers"`
	Spec       spec.Service      `json:"spec"`
}

type ContainerStatus struct {
	Name     string    `json:"name"`
	State    string    `json:"state"`
	Health   string    `json:"health,omitempty"`
	Started  time.Time `json:"started,omitzero"`
	Restarts int       `json:"restarts"`
	OOM      bool      `json:"oom,omitempty"`
	MemUsage int64     `json:"mem_usage,omitempty"`
	CPU      float64   `json:"cpu,omitempty"`
}

type LogLine struct {
	Time      string `json:"t,omitempty"`
	Container string `json:"c"`
	Stderr    bool   `json:"e,omitempty"`
	Line      string `json:"l"`
}

type Version struct {
	Version   string `json:"version"`
	Docker    string `json:"docker,omitempty"`
	Registry  string `json:"registry"`
	Principal string `json:"principal,omitempty"`
	// Features lists what this server supports beyond the base API (Feature*: "plugin-host",
	// "migrate"), so a newer CLI can tell an old server apart from a failure.
	Features []string `json:"features,omitempty"`
	// Plugins are the server's installed plugins (plugin-host), running, asleep or down, for a
	// CLI whose commands talk to one: any token may know which there are.
	Plugins []string `json:"plugins,omitempty"`
}

type Error struct {
	Error string `json:"error"`
}
