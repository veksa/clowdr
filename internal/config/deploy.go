// Package config parses deploy.yml (project side) and platform.yml (server side).
package config

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/veksa/clowdr/internal/spec"
)

// DeployFile names looked up next to the project, in order.
var DeployFile = []string{"deploy.yml", "deploy.yaml", "clowdr.yml"}

type Deploy struct {
	Project    string             `yaml:"project"`
	Envs       map[string]EnvConf `yaml:"envs"`
	Addons     []string           `yaml:"addons"`
	AcceptFrom []string           `yaml:"accept_from"` // projects whose services may join this project's network (expose_to)
	Services   map[string]Service `yaml:"services"`
	Logs       *LogsConf          `yaml:"logs"`
	Analytics  *AnalyticsConf     `yaml:"analytics"`

	// Dir is the directory deploy.yml was loaded from; service paths are relative to it.
	Dir string `yaml:"-"`
	// order keeps services in file order so `clowctl deploy` without arguments is predictable.
	order []string
}

type EnvConf struct {
	Server  string `yaml:"server"`
	Context string `yaml:"context"`
}

type Service struct {
	Path       string              `yaml:"path"`
	Build      string              `yaml:"build"`
	Dockerfile string              `yaml:"dockerfile"`
	BuildArgs  map[string]string   `yaml:"build_args"`
	Image      string              `yaml:"image"` // prebuilt image instead of docker build
	Platform   string              `yaml:"platform"`
	Port       int                 `yaml:"port"`
	Health     HealthConf          `yaml:"health"`
	Memory     Bytes               `yaml:"memory"`
	Replicas   int                 `yaml:"replicas"`
	Drain      Duration            `yaml:"drain"`
	StopGrace  Duration            `yaml:"stop_grace"`
	Switch     string              `yaml:"switch"`
	Domains    map[string][]string `yaml:"domains"`
	Routes     []Route             `yaml:"routes"`
	TLS        string              `yaml:"tls"`
	MaxBody    *Bytes              `yaml:"max_body"`
	Timeout    Duration            `yaml:"timeout"`
	NginxExtra string              `yaml:"nginx_extra"`
	Volumes    []string            `yaml:"volumes"`
	Env        []string            `yaml:"env"`
	Uses       []string            `yaml:"uses"`
	ExposeTo   []string            `yaml:"expose_to"`
	Migrate    *Migrate            `yaml:"migrate"`
	IndexNow   *IndexNow           `yaml:"indexnow"`
}

// IndexNow has clowctl submit the service's sitemap to IndexNow after a deploy or a rollback
// (docs/indexnow.md).
type IndexNow struct {
	Key     string   `yaml:"key"`     // public by design: anyone can read it at https://<host>/<key>.txt
	Sitemap string   `yaml:"sitemap"` // default DefaultSitemap
	Host    string   `yaml:"host"`    // default: the first non-wildcard domain of the env
	Envs    []string `yaml:"envs"`    // default: every env where the service has domains
}

// DefaultSitemap is the sitemap path of an indexnow block that does not name one.
const DefaultSitemap = "/sitemap.xml"

// Migrate is a service's migration image: built next to the service image, run on the server
// before the new release starts (README, Migrations).
type Migrate struct {
	Dockerfile string            `yaml:"dockerfile"`
	Build      string            `yaml:"build"`
	BuildArgs  map[string]string `yaml:"build_args"`
	Command    []string          `yaml:"command"`
	User       string            `yaml:"user"`
	Timeout    Duration          `yaml:"timeout"`
	Memory     Bytes             `yaml:"memory"`
}

// HealthConf accepts either `health: /health` or a mapping.
type HealthConf struct {
	Path      string   `yaml:"path"`
	Interval  Duration `yaml:"interval"`
	Timeout   Duration `yaml:"timeout"`
	Successes int      `yaml:"successes"`
}

func (h *HealthConf) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		h.Path = n.Value
		return nil
	}
	type plain HealthConf
	return n.Decode((*plain)(h))
}

type Route struct {
	Path       string   `yaml:"path"`
	Service    string   `yaml:"service"`
	Plugin     string   `yaml:"plugin"`
	Timeout    Duration `yaml:"timeout"`
	Buffering  *bool    `yaml:"buffering"`
	MaxBody    *Bytes   `yaml:"max_body"`
	NginxExtra string   `yaml:"nginx_extra"`
}

type LogsConf struct {
	App    *Retention `yaml:"app"`
	Trace  *Retention `yaml:"trace"`
	Metric *Retention `yaml:"metric"`
	Access *Retention `yaml:"access"`
	// Analytics is the raw analytics stream, the hot window of queries (docs/analytics.md).
	Analytics *Retention `yaml:"analytics"`
}

type Retention struct {
	Retention Duration `yaml:"retention"`
	Max       Bytes    `yaml:"max"`
}

// FindDeploy looks for deploy.yml in dir and its parents.
func FindDeploy(dir string) (string, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	for {
		for _, name := range DeployFile {
			p := filepath.Join(dir, name)
			if _, err := os.Stat(p); err == nil {
				return p, nil
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("deploy.yml not found in this directory or its parents")
		}
		dir = parent
	}
}

func LoadDeploy(path string) (*Deploy, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	d, err := ParseDeploy(b)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	d.Dir = filepath.Dir(path)
	return d, nil
}

func newStrictDecoder(b []byte) *yaml.Decoder {
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	return dec
}

func ParseDeploy(b []byte) (*Deploy, error) {
	var d Deploy
	dec := newStrictDecoder(b)
	if err := dec.Decode(&d); err != nil {
		return nil, err
	}
	var root yaml.Node
	if err := yaml.Unmarshal(b, &root); err == nil {
		d.order = serviceOrder(&root)
	}
	if err := d.validate(); err != nil {
		return nil, err
	}
	return &d, nil
}

func serviceOrder(root *yaml.Node) []string {
	if len(root.Content) == 0 || root.Content[0].Kind != yaml.MappingNode {
		return nil
	}
	m := root.Content[0]
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == "services" && m.Content[i+1].Kind == yaml.MappingNode {
			var out []string
			for j := 0; j+1 < len(m.Content[i+1].Content); j += 2 {
				out = append(out, m.Content[i+1].Content[j].Value)
			}
			return out
		}
	}
	return nil
}

func (d *Deploy) validate() error {
	if !spec.ValidName(d.Project) {
		return fmt.Errorf("project: invalid or missing name %q", d.Project)
	}
	if len(d.Services) == 0 {
		return errors.New("no services")
	}
	for name, e := range d.Envs {
		if !spec.ValidName(name) {
			return fmt.Errorf("envs: invalid env name %q", name)
		}
		if e.Server == "" && e.Context == "" {
			return fmt.Errorf("envs.%s: server or context is required", name)
		}
	}
	if d.Analytics != nil {
		if err := d.Analytics.Validate(); err != nil {
			return err
		}
	}
	for _, a := range d.Addons {
		if !spec.ValidName(a) {
			return fmt.Errorf("addons: invalid name %q", a)
		}
	}
	for name, s := range d.Services {
		for env := range s.Domains {
			if _, ok := d.Envs[env]; !ok && len(d.Envs) > 0 {
				return fmt.Errorf("service %s: domains for unknown env %q", name, env)
			}
		}
		for _, u := range s.Uses {
			if !contains(d.Addons, u) {
				return fmt.Errorf("service %s: uses %q which is not in project addons", name, u)
			}
		}
		if s.Migrate != nil {
			if s.Migrate.Dockerfile == "" {
				return fmt.Errorf("service %s: migrate.dockerfile is required", name)
			}
			if err := d.MigrateSpec(name).Validate(); err != nil {
				return fmt.Errorf("service %s: %w", name, err)
			}
		}
		if s.IndexNow != nil {
			if err := d.validateIndexNow(name, s); err != nil {
				return fmt.Errorf("service %s: %w", name, err)
			}
		}
	}
	// Validate every env's resolved specs so mistakes show up before building anything.
	envs := d.EnvNames()
	if len(envs) == 0 {
		envs = []string{""}
	}
	for _, env := range envs {
		specs, err := d.Specs(env)
		if err != nil {
			return err
		}
		if err := spec.ValidateProject(specs); err != nil {
			if env != "" {
				return fmt.Errorf("env %s: %w", env, err)
			}
			return err
		}
	}
	return nil
}

func (d *Deploy) EnvNames() []string {
	out := make([]string, 0, len(d.Envs))
	for k := range d.Envs {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ServiceNames returns services in file order.
func (d *Deploy) ServiceNames() []string {
	if len(d.order) == len(d.Services) {
		return append([]string(nil), d.order...)
	}
	out := make([]string, 0, len(d.Services))
	for k := range d.Services {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Specs resolves all services for env.
func (d *Deploy) Specs(env string) ([]spec.Service, error) {
	var out []spec.Service
	for _, name := range d.ServiceNames() {
		s, err := d.Spec(name, env)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

// Spec resolves one service for env.
func (d *Deploy) Spec(name, env string) (spec.Service, error) {
	s, ok := d.Services[name]
	if !ok {
		return spec.Service{}, fmt.Errorf("service %q is not in deploy.yml", name)
	}
	out := spec.Service{
		Name:       name,
		Port:       s.Port,
		Memory:     int64(s.Memory),
		Replicas:   s.Replicas,
		Drain:      s.Drain.D(),
		StopGrace:  s.StopGrace.D(),
		Switch:     s.Switch,
		Domains:    s.Domains[env],
		TLS:        s.TLS,
		Timeout:    s.Timeout.D(),
		NginxExtra: s.NginxExtra,
		Env:        s.Env,
		Uses:       s.Uses,
		ExposeTo:   s.ExposeTo,
		AcceptFrom: d.AcceptFrom,
		Health: spec.Health{
			Path:      s.Health.Path,
			Interval:  s.Health.Interval.D(),
			Timeout:   s.Health.Timeout.D(),
			Successes: s.Health.Successes,
		},
	}
	if s.MaxBody != nil {
		v := int64(*s.MaxBody)
		out.MaxBody = &v
	}
	if n := d.IndexNowSpec(name, env); n != nil {
		out.IndexNowKey = n.Key
	}
	for _, r := range s.Routes {
		sr := spec.Route{
			Path:       r.Path,
			Service:    r.Service,
			Plugin:     r.Plugin,
			Timeout:    r.Timeout.D(),
			Buffering:  r.Buffering,
			NginxExtra: r.NginxExtra,
		}
		if r.MaxBody != nil {
			v := int64(*r.MaxBody)
			sr.MaxBody = &v
		}
		out.Routes = append(out.Routes, sr)
	}
	for _, v := range s.Volumes {
		vol, err := parseVolume(v)
		if err != nil {
			return spec.Service{}, fmt.Errorf("service %s: %w", name, err)
		}
		out.Volumes = append(out.Volumes, vol)
	}
	out.Defaults()
	return out, nil
}

// MigrateSpec returns the service's migrate step with defaults, nil without a migrate block.
func (d *Deploy) MigrateSpec(name string) *spec.Migrate {
	s, ok := d.Services[name]
	if !ok || s.Migrate == nil {
		return nil
	}
	m := &spec.Migrate{
		Command: s.Migrate.Command,
		User:    s.Migrate.User,
		Timeout: s.Migrate.Timeout.D(),
		Memory:  int64(s.Migrate.Memory),
	}
	m.Defaults()
	return m
}

func (d *Deploy) validateIndexNow(name string, s Service) error {
	if s.IndexNow.Key == "" {
		return fmt.Errorf("indexnow.key is required, for example %s (it is public, any random string will do)", newIndexNowKey())
	}
	if !spec.ValidIndexNowKey(s.IndexNow.Key) {
		return errors.New("indexnow: key must be 8 to 128 letters, digits or '-'")
	}
	if s.Port == 0 {
		return errors.New("indexnow needs a web service: port is required")
	}
	envs := indexNowEnvs(s)
	if len(envs) == 0 {
		return errors.New("indexnow: the service has no domains to submit")
	}
	for _, env := range envs {
		if _, ok := d.Envs[env]; !ok {
			return fmt.Errorf("indexnow: unknown env %q", env)
		}
		if _, err := d.indexNow(name, env); err != nil {
			return fmt.Errorf("env %s: %w", env, err)
		}
	}
	return nil
}

// IndexNowSpec returns where to submit the service's pages in env, with the defaults filled; nil
// when the service has no indexnow block or env is not one of its envs.
func (d *Deploy) IndexNowSpec(name, env string) *spec.IndexNow {
	n, err := d.indexNow(name, env)
	if err != nil {
		return nil // validate has refused such a file already
	}
	return n
}

func (d *Deploy) indexNow(name, env string) (*spec.IndexNow, error) {
	s, ok := d.Services[name]
	if !ok || s.IndexNow == nil || !contains(indexNowEnvs(s), env) {
		return nil, nil
	}
	n := &spec.IndexNow{Host: s.IndexNow.Host, Key: s.IndexNow.Key, Sitemap: s.IndexNow.Sitemap}
	if n.Sitemap == "" {
		n.Sitemap = DefaultSitemap
	}
	domains := s.Domains[env]
	if len(domains) == 0 {
		return nil, errors.New("indexnow: the service has no domains in this env")
	}
	if n.Host == "" {
		for _, dom := range domains {
			if !strings.HasPrefix(dom, "*.") {
				n.Host = dom
				break
			}
		}
		if n.Host == "" {
			return nil, errors.New("indexnow: no domain without a wildcard to submit")
		}
	} else if !contains(domains, n.Host) {
		return nil, fmt.Errorf("indexnow: host %s is not one of the service's domains", n.Host)
	}
	if err := n.Validate(); err != nil {
		return nil, err
	}
	return n, nil
}

// indexNowEnvs are the envs of the indexnow block: the listed ones, else those with domains.
func indexNowEnvs(s Service) []string {
	if s.IndexNow.Envs != nil {
		return s.IndexNow.Envs
	}
	var out []string
	for env, domains := range s.Domains {
		if len(domains) > 0 {
			out = append(out, env)
		}
	}
	sort.Strings(out)
	return out
}

// newIndexNowKey is a fresh key to suggest when deploy.yml has none.
func newIndexNowKey() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// parseVolume parses "name:/target[:ro]". Host paths are not allowed: a project token must not
// be able to mount the host filesystem.
func parseVolume(s string) (spec.Volume, error) {
	parts := strings.Split(s, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return spec.Volume{}, fmt.Errorf("volume %q: expected name:/path[:ro]", s)
	}
	v := spec.Volume{Name: parts[0], Target: parts[1]}
	if strings.ContainsAny(v.Name, "/\\.") {
		return spec.Volume{}, fmt.Errorf("volume %q: host paths are not allowed, use a named volume", s)
	}
	if len(parts) == 3 {
		if parts[2] != "ro" {
			return spec.Volume{}, fmt.Errorf("volume %q: unknown option %q", s, parts[2])
		}
		v.RO = true
	}
	return v, nil
}

// Expand replaces ${ENV} in s. Other variables are left as they are, so shell
// syntax in build commands keeps working.
func Expand(s, env string) string {
	return strings.NewReplacer("${ENV}", env).Replace(s)
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
