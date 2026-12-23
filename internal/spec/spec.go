// Package spec holds the env-resolved service description that the CLI sends to clowdrd
// with every deploy and that clowdrd keeps in its state.
package spec

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Service is one service of a project, resolved for one env.
type Service struct {
	Name       string        `json:"name"`
	Port       int           `json:"port,omitempty"`
	Health     Health        `json:"health"`
	Memory     int64         `json:"memory,omitempty"` // bytes, 0 = unlimited
	Replicas   int           `json:"replicas"`
	Drain      time.Duration `json:"drain"`
	StopGrace  time.Duration `json:"stop_grace"`
	Switch     string        `json:"switch,omitempty"` // "" (start-first) | "stop-first"
	Domains    []string      `json:"domains,omitempty"`
	Routes     []Route       `json:"routes,omitempty"`
	TLS        string        `json:"tls,omitempty"` // "" (behind Cloudflare) | "direct"
	MaxBody    *int64        `json:"max_body,omitempty"`
	Timeout    time.Duration `json:"timeout,omitempty"`
	NginxExtra string        `json:"nginx_extra,omitempty"`
	// SleepAfter stops the service's containers after this long without a request; the next one
	// starts them and waits until they are healthy. 0 = never.
	SleepAfter time.Duration `json:"sleep_after,omitempty"`
	Volumes    []Volume      `json:"volumes,omitempty"`
	Env        []string      `json:"env,omitempty"` // names whose values come from `clowctl env set`
	Uses       []string      `json:"uses,omitempty"`
	ExposeTo   []string      `json:"expose_to,omitempty"`
	// AcceptFrom lists projects whose services may join this project's network (their
	// expose_to). It is project-wide in deploy.yml and copied into every service.
	AcceptFrom []string          `json:"accept_from,omitempty"`
	Labels     map[string]string `json:"labels,omitempty"`
	// IndexNowKey has nginx answer /<key>.txt with the key on the service's domains. Only
	// releases made by clowctl before 0.10.0 have it: the indexnow plugin serves the key since.
	// It is written into nginx config: ValidIndexNowKey keeps that safe.
	IndexNowKey string `json:"indexnow_key,omitempty"`
	// Plugins are the service's plugins.<plugin> blocks of deploy.yml, as JSON, for the deploy
	// hooks of those plugins (docs/plugin-dev.md); clowdrd does not read them.
	Plugins map[string]json.RawMessage `json:"plugins,omitempty"`
}

// Migrate is a service's migration step: a one-off container from its own image that runs
// before a new release starts and has to exit 0 for the deploy to go on (README, Migrations).
// It is not part of Service: rollback, restart and apply redeploy a Service without running it.
type Migrate struct {
	// Image is the reference clowdrd runs; it sets it from the pushed tag, clients leave it empty.
	Image   string        `json:"image,omitempty"`
	Command []string      `json:"command,omitempty"` // replaces the image's CMD
	User    string        `json:"user,omitempty"`    // "" = the image's USER, nobody when that is root
	Timeout time.Duration `json:"timeout"`
	Memory  int64         `json:"memory"`
}

// Migration limits and defaults.
const (
	MigrateTimeout    = 10 * time.Minute
	MigrateMaxTimeout = 2 * time.Hour
	MigrateMemory     = 256 << 20
)

// Defaults fills zero values.
func (m *Migrate) Defaults() {
	if m.Timeout == 0 {
		m.Timeout = MigrateTimeout
	}
	if m.Memory == 0 {
		m.Memory = MigrateMemory
	}
}

var userRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,31}(:[A-Za-z0-9_][A-Za-z0-9_.-]{0,31})?$`)

// Validate checks a migrate step after Defaults.
func (m *Migrate) Validate() error {
	if m.Timeout < time.Second || m.Timeout > MigrateMaxTimeout {
		return fmt.Errorf("migrate: timeout must be between 1s and %s", MigrateMaxTimeout)
	}
	if m.Memory < 16<<20 || m.Memory > MaxMemory {
		return errors.New("migrate: memory must be between 16m and 1024g")
	}
	if m.User != "" && !userRe.MatchString(m.User) {
		return fmt.Errorf("migrate: invalid user %q (name or uid, optionally :group)", m.User)
	}
	if len(m.Command) > 64 {
		return errors.New("migrate: command has more than 64 arguments")
	}
	for _, a := range m.Command {
		if a == "" || len(a) > 4096 || strings.ContainsRune(a, 0) {
			return errors.New("migrate: command arguments must be non-empty, without NUL, up to 4096 bytes")
		}
	}
	return nil
}

type Health struct {
	Path      string        `json:"path,omitempty"` // "" = container running is enough
	Interval  time.Duration `json:"interval"`
	Timeout   time.Duration `json:"timeout"`   // total time to become healthy
	Successes int           `json:"successes"` // consecutive successful probes required
}

type Route struct {
	Path    string `json:"path"`
	Service string `json:"service,omitempty"` // another service of the same project
	// Plugin passes the route to a server plugin's public routes (docs/plugin-dev.md), on the
	// service's own domains.
	Plugin string `json:"plugin,omitempty"`
	// Exact makes a plugin route one path instead of a folder (a deploy hook's key file).
	Exact      bool          `json:"exact,omitempty"`
	Timeout    time.Duration `json:"timeout,omitempty"`
	Buffering  *bool         `json:"buffering,omitempty"`
	MaxBody    *int64        `json:"max_body,omitempty"`
	NginxExtra string        `json:"nginx_extra,omitempty"`
}

type Volume struct {
	Name   string `json:"name"`
	Target string `json:"target"`
	RO     bool   `json:"ro,omitempty"`
}

// Limits of SleepAfter, and how long a request waits for a sleeping service before it gets a 503.
const (
	MinSleepAfter = time.Minute
	MaxSleepAfter = 7 * 24 * time.Hour
	WakeWait      = 30 * time.Second
)

// MaxMemory is the largest memory limit of one replica, 1 TiB.
const MaxMemory = 1 << 40

const (
	SwitchStartFirst = ""
	SwitchStopFirst  = "stop-first"
	TLSDirect        = "direct"
)

var (
	nameRe   = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)
	domainRe = regexp.MustCompile(`^(\*\.)?([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$`)
	envRe    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	// pathRe: URL path characters that mean the same to nginx and in an HTTP request line.
	pathRe = regexp.MustCompile(`^/[A-Za-z0-9._~!&()*+,=:@%/-]*$`)
)

// ValidName reports whether s can be used as a project, service, env or volume name.
// Names end up in container names, nginx upstream names and URL paths.
func ValidName(s string) bool { return nameRe.MatchString(s) }

// PluginImages is the repository of the server's registry that holds private plugin images:
// clowdr.local/plugin/<name>. No project can take its name.
const PluginImages = "plugin"

// ReservedProject reports whether a project may not take name s: "clowdr" names clowdrd's own
// containers, and the registry keeps private plugin images under PluginImages.
func ReservedProject(s string) bool { return s == "clowdr" || s == PluginImages }

// NamesClash reports whether two project names could claim the same container names, which are
// <project>-<service>-r<n>-<i> and <project>-<addon>: with projects a and a-b, a's service b-c
// and a-b's service c would.
func NamesClash(a, b string) bool {
	return strings.HasPrefix(a, b+"-") || strings.HasPrefix(b, a+"-")
}

func ValidDomain(s string) bool { return domainRe.MatchString(s) }

func ValidEnvName(s string) bool { return envRe.MatchString(s) }

// indexNowKeyRe is the key format of the IndexNow protocol. It is also what keeps a key safe to
// write into nginx config and into a URL path: no quotes, spaces, ';' or braces.
var indexNowKeyRe = regexp.MustCompile(`^[A-Za-z0-9-]{8,128}$`)

// ValidIndexNowKey reports whether s is an IndexNow key: 8 to 128 letters, digits or '-'.
func ValidIndexNowKey(s string) bool { return indexNowKeyRe.MatchString(s) }

// Defaults fills zero values.
func (s *Service) Defaults() {
	if s.Replicas == 0 {
		s.Replicas = 1
	}
	if s.Drain == 0 {
		s.Drain = 30 * time.Second
	}
	if s.StopGrace == 0 {
		s.StopGrace = 10 * time.Second
	}
	if s.Health.Interval == 0 {
		s.Health.Interval = time.Second
	}
	if s.Health.Timeout == 0 {
		s.Health.Timeout = 60 * time.Second
	}
	if s.Health.Successes == 0 {
		s.Health.Successes = 2
	}
}

// Validate checks the spec on its own. Cross-service checks (route targets) live in
// ValidateProject, domain ownership is checked by clowdrd against platform.yml.
func (s *Service) Validate() error {
	if !ValidName(s.Name) {
		return fmt.Errorf("service %q: invalid name (lowercase letters, digits, '-')", s.Name)
	}
	errf := func(format string, a ...any) error {
		return fmt.Errorf("service %s: "+format, append([]any{s.Name}, a...)...)
	}
	if s.Port < 0 || s.Port > 65535 {
		return errf("invalid port %d", s.Port)
	}
	if (len(s.Domains) > 0 || len(s.Routes) > 0) && s.Port == 0 {
		return errf("port is required when domains or routes are set")
	}
	if p, q, _ := strings.Cut(s.Health.Path, "?"); s.Health.Path != "" && (!pathRe.MatchString(p) || strings.ContainsAny(q, " \t\r\n#")) {
		return errf("health path must be a URL path starting with /")
	}
	if s.Health.Path != "" && s.Port == 0 {
		return errf("port is required for an http health check")
	}
	if s.Replicas < 0 || s.Replicas > 32 {
		return errf("replicas must be between 0 and 32")
	}
	// Quotas sum replicas × memory: a bound keeps that sum from wrapping around.
	if s.Memory < 0 || s.Memory > MaxMemory {
		return errf("memory must be between 0 and 1024g")
	}
	switch s.Switch {
	case SwitchStartFirst, SwitchStopFirst:
	default:
		return errf("switch must be stop-first or empty")
	}
	switch s.TLS {
	case "", TLSDirect:
	default:
		return errf("tls must be direct or empty")
	}
	seen := map[string]bool{}
	for _, d := range s.Domains {
		if !ValidDomain(d) {
			return errf("invalid domain %q", d)
		}
		if seen[d] {
			return errf("duplicate domain %q", d)
		}
		seen[d] = true
	}
	paths := map[string]bool{}
	for _, r := range s.Routes {
		if !pathRe.MatchString(r.Path) {
			return errf("invalid route path %q", r.Path)
		}
		if paths[r.Path] {
			return errf("duplicate route %q", r.Path)
		}
		paths[r.Path] = true
		if r.Service != "" && !ValidName(r.Service) {
			return errf("route %s: invalid service %q", r.Path, r.Service)
		}
		if r.Plugin != "" {
			switch {
			case !ValidName(r.Plugin):
				return errf("route %s: invalid plugin %q", r.Path, r.Plugin)
			case r.Service != "":
				return errf("route %s: a route goes to a service or to a plugin, not both", r.Path)
			case r.NginxExtra != "":
				return errf("route %s: a plugin route takes no nginx_extra", r.Path)
			case r.Exact && strings.HasSuffix(r.Path, "/"):
				return errf("route %s: an exact plugin route is a path, not a folder", r.Path)
			case !r.Exact && (r.Path == "/" || !strings.HasSuffix(r.Path, "/")):
				return errf("route %s: a plugin route is a folder other than / (ends with /)", r.Path)
			}
		} else if r.Exact {
			return errf("route %s: only a plugin route is exact", r.Path)
		}
	}
	for _, v := range s.Volumes {
		if !ValidName(v.Name) {
			return errf("invalid volume name %q", v.Name)
		}
		if !strings.HasPrefix(v.Target, "/") {
			return errf("volume %s: target must be an absolute path", v.Name)
		}
	}
	for _, e := range s.Env {
		if !ValidEnvName(e) {
			return errf("invalid env name %q", e)
		}
	}
	for name, c := range s.Plugins {
		if !ValidName(name) {
			return errf("plugins: invalid plugin name %q", name)
		}
		if len(c) > 64<<10 {
			return errf("plugins.%s: larger than 64 KB", name)
		}
	}
	if err := s.validateSleep(); err != nil {
		return errf("sleep_after: %w", err)
	}
	if s.IndexNowKey != "" && !ValidIndexNowKey(s.IndexNowKey) {
		return errf("indexnow key must be 8 to 128 letters, digits or '-'")
	}
	for _, u := range slices.Concat(s.Uses, s.ExposeTo, s.AcceptFrom) {
		if !ValidName(u) {
			return errf("invalid name %q", u)
		}
	}
	return nil
}

// proxyPassRe finds a proxy_pass directive in a raw snippet, and none of its longer namesakes.
var proxyPassRe = regexp.MustCompile(`\bproxy_pass\b`)

// validateSleep refuses what would leave a sleeping service unreachable: only a request nginx
// passes to it wakes it, and it answers once its health check does.
func (s *Service) validateSleep() error {
	switch {
	case s.SleepAfter == 0:
		return nil
	case s.SleepAfter < MinSleepAfter || s.SleepAfter > MaxSleepAfter:
		return fmt.Errorf("must be between %s and %s", MinSleepAfter, MaxSleepAfter)
	case s.Port == 0 || s.Health.Path == "":
		return errors.New("needs a port and a health path: a request waits for them when it wakes the service")
	case len(s.ExposeTo) > 0:
		return errors.New("not with expose_to: other projects reach the container without nginx, which would not wake it")
	}
	extras, timeouts := []string{s.NginxExtra}, []time.Duration{s.Timeout}
	for _, r := range s.Routes {
		if r.Plugin == "" {
			extras, timeouts = append(extras, r.NginxExtra), append(timeouts, r.Timeout)
		}
	}
	if slices.ContainsFunc(extras, proxyPassRe.MatchString) {
		return errors.New("not with a proxy_pass in nginx_extra: it reaches the container without waking it")
	}
	if slices.ContainsFunc(timeouts, shorterThanWake) {
		return fmt.Errorf("a timeout must be longer than %s, the time a request may wait for the service to wake", WakeWait)
	}
	return nil
}

// shorterThanWake reports whether nginx would give up on a request before clowdrd answers it.
func shorterThanWake(timeout time.Duration) bool { return timeout > 0 && timeout <= WakeWait }

// Reachable returns the services requests from outside get to: they have a domain, or a route of
// one that has leads to them. No other service that sleeps would ever wake.
func Reachable(services []Service) map[string]bool {
	out := map[string]bool{}
	for _, s := range services {
		if len(s.Domains) == 0 {
			continue
		}
		out[s.Name] = true
		for _, r := range s.Routes {
			if r.Service != "" {
				out[r.Service] = true
			}
		}
	}
	return out
}

// ValidateProject checks a set of services that belong to one project.
func ValidateProject(services []Service) error {
	byName := map[string]Service{}
	for _, s := range services {
		byName[s.Name] = s
	}
	domains := map[string]string{}
	for _, s := range services {
		if err := s.Validate(); err != nil {
			return err
		}
		for _, d := range s.Domains {
			if other, ok := domains[d]; ok {
				return fmt.Errorf("domain %s is used by both %s and %s", d, other, s.Name)
			}
			domains[d] = s.Name
		}
		for _, r := range s.Routes {
			if r.Service == "" {
				continue
			}
			to, ok := byName[r.Service]
			if !ok {
				return fmt.Errorf("service %s: route %s points to unknown service %s", s.Name, r.Path, r.Service)
			}
			if to.SleepAfter > 0 && shorterThanWake(r.Timeout) {
				return fmt.Errorf("service %s: route %s: %s may sleep (sleep_after), so the timeout must be longer than %s", s.Name, r.Path, r.Service, WakeWait)
			}
		}
	}
	return nil
}
