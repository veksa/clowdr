package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/veksa/clowdr/internal/spec"
)

const DefaultPlatformPath = "/etc/clowdr/platform.yml"

// Platform is /etc/clowdr/platform.yml, owned by the host admin.
type Platform struct {
	// Domain serves the API and registry on deploy.<Domain>. Empty = https://<ip>:7443 with a
	// self-signed certificate.
	Domain string `yaml:"domain"`
	// Listen is where clowdrd's API listens. nginx proxies deploy.<Domain> to it.
	Listen string `yaml:"listen"`
	// ACMEEmail is used for Let's Encrypt registration.
	ACMEEmail string `yaml:"acme_email"`
	// ACMEDirectory overrides the ACME server (Let's Encrypt staging, Pebble in tests).
	ACMEDirectory string `yaml:"acme_directory"`

	Nginx          NginxConf               `yaml:"nginx"`
	TrustedProxies []string                `yaml:"trusted_proxies"` // "cloudflare" or CIDRs
	Projects       map[string]ProjectConf  `yaml:"projects"`
	Addons         map[string]AddonConf    `yaml:"addons"`
	External       map[string]ExternalConf `yaml:"external"`
	Logs           LogsConf                `yaml:"logs"`
	Notify         NotifyConf              `yaml:"notify"`
	Install        map[string]InstallConf  `yaml:"install"`
	Limits         LimitsConf              `yaml:"limits"`
	NPM            NPMConf                 `yaml:"npm"`
	// Plugins is the older name of npm.marketplace, read when that is not set.
	Plugins   MarketplaceConf       `yaml:"plugins"`
	Analytics PlatformAnalyticsConf `yaml:"analytics"`

	// npmSet is whether the file sets anything of npm (or plugins): the defaults fill NPM in
	// on every server, which declares the npm plugin only when the file does.
	npmSet bool
}

// PlatformAnalyticsConf is the server's side of product analytics (docs/analytics.md).
type PlatformAnalyticsConf struct {
	Archive struct {
		// AllowPrivate lists archive endpoints (host:port, as in the endpoint URL) that may be
		// on a private, loopback or link-local address: an S3 on this host or its network. Any
		// other endpoint that resolves there is refused, since a project token sets it.
		AllowPrivate []string `yaml:"allow_private"`
	} `yaml:"archive"`
	// RollupCache is how much decoded rollups queries keep in memory (default 64m); the
	// plugin's memory limit is this plus AnalyticsHeadroom.
	RollupCache Bytes `yaml:"rollup_cache"`
}

// MarketplaceConf configures the Claude Code plugin marketplace of the npm plugin, at /plugins/
// on the deploy host (npm.marketplace, docs/plugins.md). Every key is optional.
type MarketplaceConf struct {
	// Name is the marketplace's name, typed after "@" when a plugin is installed. Default:
	// MarketplaceName. Changing it later makes every user set the marketplace up again.
	Name string `yaml:"name" json:"name,omitempty"`
	// Owner is the marketplace's owner shown by Claude Code. Default: the domain.
	Owner string `yaml:"owner" json:"owner,omitempty"`
	// MaxZip caps a plugin's zip: a publish whose zip would be larger is refused.
	MaxZip Bytes `yaml:"max_zip" json:"max_zip,omitempty"`
}

// DefaultPluginMaxZip is plugins.max_zip unless set; PluginMaxZipCap is the most it may be,
// Claude Code's own download limit.
const (
	DefaultPluginMaxZip = 64 << 20
	PluginMaxZipCap     = 256 << 20
)

var (
	marketplaceNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	nonNameRe         = regexp.MustCompile(`[^a-z0-9]+`)
)

// MarketplaceName is the marketplace's name: c.Name, else "clowdr-" and the domain with every
// run of other characters than a-z and 0-9 made one dash ("example.com" → "clowdr-example-com").
// Without a domain, the host the client used stands in, without its port.
func MarketplaceName(c MarketplaceConf, domain, host string) string {
	if c.Name != "" {
		return c.Name
	}
	if domain == "" {
		domain = host
		if h, _, err := net.SplitHostPort(host); err == nil {
			domain = h
		}
	}
	s := strings.Trim(nonNameRe.ReplaceAllString(strings.ToLower(domain), "-"), "-")
	if s == "" {
		s = "local"
	}
	return "clowdr-" + s
}

// ValidMarketplaceName refuses a name Claude Code would not take: other characters than
// letters, digits, '.', '_' and '-', "..", more than 128 characters, the "claudeai-" prefix, names
// it keeps for itself, and anything with "claude" or "anthropic" in it, which it may read as an
// imitation of an official marketplace. The error states the rule.
func ValidMarketplaceName(n string) error {
	l := strings.ToLower(n)
	switch {
	case !marketplaceNameRe.MatchString(n) || strings.Contains(n, ".."):
		return errors.New(`a marketplace name uses only letters, digits, '.', '_' and '-', starts with a letter or digit, has no "..", and is at most 128 characters`)
	case strings.Contains(l, "claude") || strings.Contains(l, "anthropic"):
		return errors.New(`Claude Code refuses marketplace names containing "claude" or "anthropic" (they read as its own)`)
	}
	switch l {
	case "inline", "builtin", "skills-dir", "synced", "org", "org-provisioned", "unknown", "healthcare", "life-sciences", "agent-skills",
		"constructor", "hasownproperty", "isprototypeof", "propertyisenumerable", "tolocalestring", "tostring", "valueof":
		return errors.New("Claude Code reserves this marketplace name")
	}
	return nil
}

// NPMConf configures the private npm registry at /npm/ on the deploy host.
type NPMConf struct {
	// Publish allows publishing on this server. Only one server should have it; the others
	// serve what they have read-only.
	Publish bool `yaml:"publish" json:"publish,omitempty"`
	// Keep is how many versions of a package retention keeps (by semver), besides every version
	// a dist-tag points at.
	Keep int `yaml:"keep" json:"keep,omitempty"`
	// Grace is how long an old version stays deprecated before the sweep deletes it.
	Grace Duration `yaml:"grace" json:"grace,omitempty"`
	// MaxPublish caps one publish request body (the tarball travels base64-encoded in it).
	MaxPublish Bytes `yaml:"max_publish" json:"max_publish,omitempty"`
	// Marketplace is the Claude Code plugin marketplace built from the registry.
	Marketplace MarketplaceConf `yaml:"marketplace" json:"-"`
}

// DefaultNginxImage is the ingress image when platform.yml names none. It carries a version:
// clowdrd pulls the image only when it is missing and recreates the container only when the
// name changes, so a moving tag (nginx:alpine) would stay on whatever was pulled first.
const DefaultNginxImage = "nginx:1.31.9-alpine"

// VersionedImage is a heuristic for whether an image reference names a version: a digest, or
// a tag with a digit in it (nginx:1.31.9-alpine). It catches the tags that plainly move (no
// tag, latest, alpine, stable, mainline), which clowdrd never pulls again once the image is on
// the host. Moving tags with digits in them (nginx:1-alpine, nginx:1.31-alpine,
// nginx:alpine3.22) pass as versioned, and so does any x.y.z tag, which upstream rebuilds for
// base image fixes: only a digest names one image.
func VersionedImage(ref string) bool {
	if strings.Contains(ref, "@") {
		return true
	}
	name := ref[strings.LastIndex(ref, "/")+1:]
	_, tag, ok := strings.Cut(name, ":")
	return ok && strings.ContainsAny(tag, "0123456789")
}

type NginxConf struct {
	Image                 string   `yaml:"image"`
	WorkerShutdownTimeout Duration `yaml:"worker_shutdown_timeout"`
	ClientMaxBodySize     Bytes    `yaml:"client_max_body_size"`
}

// ProjectConf seeds a project declaratively; `clowctl project create` does the same at runtime.
type ProjectConf struct {
	Domains []string `yaml:"domains"`
	Addons  []string `yaml:"addons"`
	Memory  Bytes    `yaml:"memory"`
}

type AddonConf struct {
	Image  string   `yaml:"image"`
	Memory Bytes    `yaml:"memory"`
	Port   int      `yaml:"port"`
	Volume string   `yaml:"volume"` // mount target for the data volume
	Allow  []string `yaml:"allow"`
}

type ExternalConf struct {
	Share map[string]struct {
		Env map[string]string `yaml:"env"`
	} `yaml:"share"`
}

// InstallConf declares a server plugin clowdrd keeps installed (docs/plugin-host.md): an
// official one by its name alone, any other from Image.
type InstallConf struct {
	Image  string   `yaml:"image"`
	Grants []string `yaml:"grants"`
	Memory Bytes    `yaml:"memory"`
	// Reserve is what it counts against the server (the container's soft limit); 0 is its
	// manifest's, or Memory.
	Reserve Bytes             `yaml:"reserve"`
	Env     map[string]string `yaml:"env"`
	// Config is the plugin's own settings; it gets them as JSON in $CLOWDR_CONFIG.
	Config map[string]any `yaml:"config"`
}

// NPMPluginConfig is the config of the official npm plugin, which npm and plugins of
// platform.yml (from before it) give too.
type NPMPluginConfig struct {
	NPM         NPMConf         `json:"npm"`
	Marketplace MarketplaceConf `json:"marketplace"`
}

// legacyNPM is the npm plugin's config from npm and plugins of platform.yml.
func (p *Platform) legacyNPM() map[string]any {
	return asMap(NPMPluginConfig{NPM: p.NPM, Marketplace: p.NPM.Marketplace})
}

// AnalyticsPluginConfig is the analytics plugin's config ($CLOWDR_CONFIG), from platform.yml:
// the hot window of raw records (logs.analytics) and the analytics section.
type AnalyticsPluginConfig struct {
	Retention    Duration `json:"retention"`
	RollupCache  Bytes    `json:"rollup_cache,omitempty"`
	AllowPrivate []string `json:"allow_private,omitempty"`
}

// legacyAnalytics is the analytics plugin's config from platform.yml.
func (p *Platform) legacyAnalytics() map[string]any {
	c := AnalyticsPluginConfig{RollupCache: p.Analytics.RollupCache, AllowPrivate: p.Analytics.Archive.AllowPrivate}
	if p.Logs.Analytics != nil {
		c.Retention = p.Logs.Analytics.Retention
	}
	return asMap(c)
}

// asMap is a plugin's config as the JSON object the plugin reads from $CLOWDR_CONFIG.
func asMap(v any) map[string]any {
	b, _ := json.Marshal(v)
	var m map[string]any
	json.Unmarshal(b, &m)
	return m
}

// OfficialConfig is the config platform.yml gives an official plugin it configures without an
// install: entry (npm, analytics), and whether it does.
func (p *Platform) OfficialConfig(name string) (InstallConf, bool) {
	switch name {
	case "npm":
		return InstallConf{Config: p.legacyNPM()}, true
	case "analytics":
		c := InstallConf{Config: p.legacyAnalytics()}
		if p.Analytics.RollupCache > 0 {
			c.Memory = p.Analytics.RollupCache + AnalyticsHeadroom
		}
		return c, true
	}
	return InstallConf{}, false
}

// AnalyticsHeadroom is the analytics plugin's memory besides its rollup cache: the limit it asks
// for is its default cache plus this, and a rollup_cache set in platform.yml plus this.
const AnalyticsHeadroom = 96 << 20

// DeclaredPlugins are the plugins platform.yml declares: install; npm and plugins, which
// declare the official npm plugin with them; notify.telegram, which declares the official
// telegram plugin with its token and chat.
func (p *Platform) DeclaredPlugins() map[string]InstallConf {
	out := map[string]InstallConf{}
	for name, c := range p.Install {
		out[name] = c
	}
	if p.npmSet {
		if _, ok := out["npm"]; !ok {
			out["npm"], _ = p.OfficialConfig("npm")
		}
	}
	if p.Analytics.RollupCache != 0 || len(p.Analytics.Archive.AllowPrivate) > 0 {
		if _, ok := out["analytics"]; !ok {
			out["analytics"], _ = p.OfficialConfig("analytics")
		}
	}
	if tg := p.Notify.Telegram; tg.Token != "" && tg.ChatID != "" {
		if _, ok := out["telegram"]; !ok {
			out["telegram"] = InstallConf{Env: map[string]string{"TELEGRAM_TOKEN": tg.Token, "TELEGRAM_CHAT_ID": tg.ChatID}}
		}
	}
	return out
}

// NotifyConf is from before the telegram plugin: clowdrd installs the official telegram plugin
// with these settings (and keeps it installed), so a server set up this way keeps its alerts.
type NotifyConf struct {
	Telegram struct {
		Token  string `yaml:"token"`
		ChatID string `yaml:"chat_id"`
	} `yaml:"telegram"`
}

type LimitsConf struct {
	// ReserveMemory is kept free for the OS, docker, nginx and clowdrd when checking
	// whether a second instance fits.
	ReserveMemory Bytes `yaml:"reserve_memory"`
	DiskFreeAlert int   `yaml:"disk_free_alert"` // percent
	// Pids caps processes per container (fork bombs); CPUs caps cores per container, 0 = no cap.
	Pids int64   `yaml:"pids"`
	CPUs float64 `yaml:"cpus"`
	// MaxBlob caps one pushed image layer; pushes also stop while the disk is nearly full.
	MaxBlob Bytes `yaml:"max_blob"`
}

// DefaultPlatform is written to /etc/clowdr/platform.yml on first start.
const DefaultPlatform = `# clowdr platform config. Owned by the host admin; projects cannot change it.
# domain: example.com          # API and registry on deploy.example.com (Let's Encrypt)
# acme_email: ops@example.com
listen: 127.0.0.1:7070
trusted_proxies: [cloudflare]

nginx:
  image: nginx:1.31.9-alpine   # pinned: clowdrd pulls only a missing image, so a moving tag never updates
  worker_shutdown_timeout: 30s

# projects:
#   myproject: { domains: [example.com, "*.example.com"], addons: [redis], memory: 600m }

addons:
  redis:
    image: redis:7-alpine
    memory: 64m
    port: 6379
    volume: /data
    allow: []

logs:
  app:    { retention: 14d, max: 200MB }
  trace:  { retention: 7d, max: 2GB }
  metric: { retention: 30d, max: 500MB }
  access: { retention: 30d, max: 500MB }
  analytics: { retention: 35d, max: 2GB }   # raw analytics events: the hot window of queries

limits:
  reserve_memory: 150m
  disk_free_alert: 15
  pids: 1024           # processes per container
  max_blob: 10g        # largest image layer a push may upload
  # cpus: 1            # cores per container (default: no cap)

# Server plugins clowdrd keeps installed (docs/plugin-host.md): an official one by name, any other
# from its image. The same as clowctl plugin install, kept in this file.
# install:
#   telegram: { env: { TELEGRAM_TOKEN: "...", TELEGRAM_CHAT_ID: "..." } }
#   ota: { image: ghcr.io/acme/ota@sha256:..., grants: [http:public, http:project], memory: 32m }
# The older form of the telegram plugin, still read:
# notify:
#   telegram: { token: "...", chat_id: "..." }

# The npm plugin (installed when this section is set): a private npm registry at
# https://deploy.<domain>/npm/ (tokens: clowctl npm token), and the Claude Code plugin
# marketplace at https://deploy.<domain>/plugins/marketplace.json, built from the packages marked
# "claude-plugin": true (users: clowctl npm marketplace setup).
# npm:
#   publish: true       # only on the one server that accepts publishes
#   keep: 3             # versions kept per package, besides dist-tagged ones
#   grace: 14d          # how long an old version stays deprecated before it is deleted
#   max_publish: 64m    # largest publish request
#   marketplace:
#     name: clowdr-example-com   # marketplace name (default: clowdr-<domain, dots as dashes>)
#     owner: Example Inc.        # shown as the owner (default: the domain)
#     max_zip: 64m               # largest plugin zip a publish may make (at most 256m)

# The analytics plugin (installed when this section is set), product analytics (docs/analytics.md).
# analytics:
#   archive:
#     allow_private: [127.0.0.1:9000]   # archive endpoints allowed on private addresses (an S3 on this host)
#   rollup_cache: 64m                   # decoded rollups kept for queries (the plugin gets it + 96m)
`

func LoadPlatform(path string) (*Platform, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	p, err := ParsePlatform(b)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return p, nil
}

func ParsePlatform(b []byte) (*Platform, error) {
	var p Platform
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&p); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if err := checkSetNPM(b); err != nil {
		return nil, err
	}
	// the older top-level plugins: section is the marketplace's when npm.marketplace is not set
	if (p.Plugins != MarketplaceConf{}) {
		if (p.NPM.Marketplace != MarketplaceConf{}) {
			return nil, errors.New("plugins: and npm.marketplace: are the same settings, the older name and the new one: keep npm.marketplace only")
		}
		p.NPM.Marketplace, p.Plugins = p.Plugins, MarketplaceConf{}
	}
	p.npmSet = p.NPM != NPMConf{}
	p.defaults()
	if err := p.validate(); err != nil {
		return nil, err
	}
	return &p, nil
}

// checkSetNPM refuses npm values that are written but would be replaced by a default: zero
// is "not set" for keep, grace and max_publish, so "keep: 0" would quietly mean 3.
func checkSetNPM(b []byte) error {
	var probe struct {
		NPM struct {
			Keep        *int      `yaml:"keep"`
			Grace       *Duration `yaml:"grace"`
			MaxPublish  *Bytes    `yaml:"max_publish"`
			Marketplace struct {
				MaxZip *Bytes `yaml:"max_zip"`
			} `yaml:"marketplace"`
		} `yaml:"npm"`
		Plugins struct {
			MaxZip *Bytes `yaml:"max_zip"`
		} `yaml:"plugins"`
	}
	if err := yaml.Unmarshal(b, &probe); err != nil {
		return err
	}
	if k := probe.NPM.Keep; k != nil && *k < 1 {
		return fmt.Errorf("npm.keep: must be at least 1, got %d", *k)
	}
	if g := probe.NPM.Grace; g != nil && *g <= 0 {
		return errors.New("npm.grace: must be longer than 0")
	}
	if m := probe.NPM.MaxPublish; m != nil && *m <= 0 {
		return errors.New("npm.max_publish: must be larger than 0")
	}
	if m := probe.Plugins.MaxZip; m != nil && *m <= 0 {
		return errors.New("plugins.max_zip: must be larger than 0")
	}
	if m := probe.NPM.Marketplace.MaxZip; m != nil && *m <= 0 {
		return errors.New("npm.marketplace.max_zip: must be larger than 0")
	}
	return nil
}

func (p *Platform) defaults() {
	if p.Listen == "" {
		p.Listen = "127.0.0.1:7070"
	}
	if p.Nginx.Image == "" {
		p.Nginx.Image = DefaultNginxImage
	}
	if p.Nginx.WorkerShutdownTimeout == 0 {
		p.Nginx.WorkerShutdownTimeout = Duration(30e9)
	}
	if p.Limits.MaxBlob == 0 {
		p.Limits.MaxBlob = 10 << 30
	}
	if p.NPM.Keep == 0 {
		p.NPM.Keep = 3
	}
	if p.NPM.Grace == 0 {
		p.NPM.Grace = Duration(14 * 24 * time.Hour)
	}
	if p.NPM.MaxPublish == 0 {
		p.NPM.MaxPublish = 64 << 20
	}
	if p.NPM.Marketplace.MaxZip == 0 {
		p.NPM.Marketplace.MaxZip = DefaultPluginMaxZip
	}
	if p.Limits.Pids == 0 {
		p.Limits.Pids = 1024
	}
	if p.Limits.ReserveMemory == 0 {
		p.Limits.ReserveMemory = 150 << 20
	}
	if p.Limits.DiskFreeAlert == 0 {
		p.Limits.DiskFreeAlert = 15
	}
	for name, a := range p.Addons {
		if a.Port == 0 && name == "redis" {
			a.Port = 6379
		}
		if a.Volume == "" && name == "redis" {
			a.Volume = "/data"
		}
		p.Addons[name] = a
	}
	if p.Logs.App == nil {
		p.Logs.App = &Retention{Retention: Duration(14 * 24 * 3600e9), Max: 200 << 20}
	}
	if p.Logs.Metric == nil {
		p.Logs.Metric = &Retention{Retention: Duration(30 * 24 * 3600e9), Max: 500 << 20}
	}
	if p.Logs.Trace == nil {
		p.Logs.Trace = &Retention{Retention: Duration(7 * 24 * 3600e9), Max: 2 << 30}
	}
	if p.Logs.Access == nil {
		p.Logs.Access = &Retention{Retention: Duration(30 * 24 * 3600e9), Max: 500 << 20}
	}
	if p.Logs.Analytics == nil {
		p.Logs.Analytics = &Retention{Retention: Duration(35 * 24 * 3600e9), Max: 2 << 30}
	}
}

func (p *Platform) validate() error {
	if p.Domain != "" && !spec.ValidDomain(p.Domain) {
		return fmt.Errorf("domain: invalid %q", p.Domain)
	}
	for name, pr := range p.Projects {
		if !spec.ValidName(name) {
			return fmt.Errorf("projects: invalid name %q", name)
		}
		if spec.ReservedProject(name) {
			return fmt.Errorf("projects: name %q is reserved", name)
		}
		for _, d := range pr.Domains {
			if !spec.ValidDomain(d) {
				return fmt.Errorf("projects.%s: invalid domain %q", name, d)
			}
		}
		for _, a := range pr.Addons {
			if _, ok := p.Addons[a]; !ok {
				return fmt.Errorf("projects.%s: unknown addon %q", name, a)
			}
		}
	}
	for name := range p.Install {
		if !spec.ValidName(name) {
			return fmt.Errorf("install: invalid plugin name %q", name)
		}
	}
	for name, a := range p.Addons {
		if !spec.ValidName(name) {
			return fmt.Errorf("addons: invalid name %q", name)
		}
		if a.Image == "" {
			return fmt.Errorf("addons.%s: image is required", name)
		}
	}
	m := p.NPM.Marketplace
	if m.Name != "" {
		if err := ValidMarketplaceName(m.Name); err != nil {
			return fmt.Errorf("npm.marketplace.name %q: %v", m.Name, err)
		}
	} else if p.Domain != "" {
		n := MarketplaceName(m, p.Domain, "")
		if err := ValidMarketplaceName(n); err != nil {
			return fmt.Errorf("npm.marketplace.name: the plugin marketplace's default name %q, made from domain %q, will not do: %v; set npm.marketplace.name in platform.yml", n, p.Domain, err)
		}
	}
	if m.MaxZip < 0 || m.MaxZip > PluginMaxZipCap {
		return fmt.Errorf("npm.marketplace.max_zip: from 1 byte to %d (Claude Code downloads at most 256 MiB)", PluginMaxZipCap)
	}
	if p.NPM.MaxPublish < 0 {
		return fmt.Errorf("npm.max_publish: must be positive")
	}
	for _, tp := range p.TrustedProxies {
		if tp != "cloudflare" && !strings.Contains(tp, "/") {
			return fmt.Errorf("trusted_proxies: %q is neither cloudflare nor a CIDR", tp)
		}
	}
	return nil
}

// DeployHost is the host name the API and registry are served on, or "" without a domain.
func (p *Platform) DeployHost() string {
	if p.Domain == "" {
		return ""
	}
	return "deploy." + p.Domain
}

// AddonAllowed reports whether project may run addon.
func (p *Platform) AddonAllowed(addon, project string) bool {
	a, ok := p.Addons[addon]
	if !ok {
		return false
	}
	return contains(a.Allow, project) || contains(a.Allow, "*")
}
