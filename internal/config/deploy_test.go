package config

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/veksa/clowdr/internal/spec"
)

const planExample = `
project: shop

envs:
  dev:  { server: https://deploy.example.net }
  prod: { server: https://deploy.example.com }

addons: [redis]

services:
  server:
    path: server
    build: yarn install && yarn build --type ${ENV}
    dockerfile: .ci/docker/Dockerfile
    port: 3000
    health: /health
    memory: 450m
    drain: 30s
    uses: [redis]
    domains:
      prod: [api.example.com]
      dev:  [api.example.net]
    routes:
      - { path: /ws, timeout: 24h, buffering: false }
      - { path: /_ota/, plugin: ota }
    volumes:
      - data:/var/www/data

  admin:
    path: admin
    build: yarn install && yarn build:${ENV}
    dockerfile: .ci/docker/Dockerfile
    build_args: { TYPE: "${ENV}" }
    port: 3000
    health: { path: /health, timeout: 2m, successes: 3 }
    memory: 200m
    domains: { prod: [admin.example.com], dev: [admin.example.net] }
    env: [ADMIN_ALLOWED_IPS]

  landing:
    path: landing
    port: 8080
    memory: 32m
    max_body: 8m
    domains: { prod: [example.com], dev: [example.net] }
`

func TestParsePlanExample(t *testing.T) {
	d, err := ParseDeploy([]byte(planExample))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(d.ServiceNames(), ","); got != "server,admin,landing" {
		t.Fatalf("order = %s", got)
	}
	s, err := d.Spec("server", "prod")
	if err != nil {
		t.Fatal(err)
	}
	if s.Memory != 450<<20 || s.Port != 3000 || s.Drain != 30*time.Second || s.Replicas != 1 {
		t.Fatalf("bad spec %+v", s)
	}
	if len(s.Domains) != 1 || s.Domains[0] != "api.example.com" {
		t.Fatalf("domains %v", s.Domains)
	}
	if r := s.Routes[0]; r.Path != "/ws" || r.Timeout != 24*time.Hour || r.Buffering == nil || *r.Buffering {
		t.Fatalf("route %+v", r)
	}
	if r := s.Routes[1]; r.Path != "/_ota/" || r.Plugin != "ota" {
		t.Fatalf("plugin route %+v", r)
	}
	if v := s.Volumes[0]; v.Name != "data" || v.Target != "/var/www/data" {
		t.Fatalf("volume %+v", v)
	}
	if s.Health.Path != "/health" || s.Health.Successes != 2 {
		t.Fatalf("health %+v", s.Health)
	}
	a, _ := d.Spec("admin", "dev")
	if a.Health.Timeout != 2*time.Minute || a.Health.Successes != 3 || a.Domains[0] != "admin.example.net" {
		t.Fatalf("admin %+v", a)
	}
	l, _ := d.Spec("landing", "prod")
	if l.MaxBody == nil || *l.MaxBody != 8<<20 || l.Health.Path != "" {
		t.Fatalf("landing %+v", l)
	}
	if got := Expand(d.Services["admin"].BuildArgs["TYPE"], "prod"); got != "prod" {
		t.Fatalf("expand = %q", got)
	}
}

func TestParseErrors(t *testing.T) {
	base := "project: p\nenvs: {prod: {server: https://x}}\n"
	cases := map[string]string{
		"unknown field":       "services: {a: {port: 1, prot: 2}}",
		"bad project":         "services: {a: {port: 1}}\nproject: P!",
		"no services":         "services: {}",
		"host volume":         "services: {a: {volumes: [/etc:/x]}}",
		"domain without port": "services: {a: {domains: {prod: [a.com]}}}",
		"unknown env":         "services: {a: {port: 1, domains: {stage: [a.com]}}}",
		"bad domain":          "services: {a: {port: 1, domains: {prod: [a_b.com]}}}",
		"dup domain":          "services: {a: {port: 1, domains: {prod: [a.com]}}, b: {port: 1, domains: {prod: [a.com]}}}",
		"unknown route svc":   "services: {a: {port: 1, routes: [{path: /x, service: nope}]}}",
		"bad route path":      "services: {a: {port: 1, routes: [{path: 'x;'}]}}",
		"plugin and service":  "services: {a: {port: 1, routes: [{path: /x/, plugin: ota, service: a}]}}",
		"uses not in addons":  "services: {a: {uses: [redis]}}",
		"bad switch":          "services: {a: {switch: blue-green}}",
		"bad memory":          "services: {a: {memory: lots}}",
		"bad env name":        "services: {a: {env: [A-B]}}",
		"migrate no file":     "services: {a: {migrate: {timeout: 5m}}}",
		"migrate timeout":     "services: {a: {migrate: {dockerfile: Dockerfile.migrate, timeout: 3h}}}",
		"migrate memory":      "services: {a: {migrate: {dockerfile: Dockerfile.migrate, memory: 1m}}}",
		"migrate user":        "services: {a: {migrate: {dockerfile: Dockerfile.migrate, user: 'a b'}}}",
		"migrate field":       "services: {a: {migrate: {dockerfile: Dockerfile.migrate, image: x}}}",
	}
	for name, tail := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseDeploy([]byte(base + tail)); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

func TestUnits(t *testing.T) {
	for in, want := range map[string]int64{"450m": 450 << 20, "1g": 1 << 30, "200MB": 200 << 20, "8m": 8 << 20, "0": 0, "512": 512, "64Mi": 64 << 20} {
		got, err := ParseBytes(in)
		if err != nil || got != want {
			t.Errorf("ParseBytes(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for in, want := range map[string]time.Duration{"30s": 30 * time.Second, "14d": 14 * 24 * time.Hour, "1h": time.Hour} {
		got, err := ParseDuration(in)
		if err != nil || got != want {
			t.Errorf("ParseDuration(%q) = %v, %v", in, got, err)
		}
	}
	if _, err := ParseDuration("-1s"); err == nil {
		t.Error("negative duration accepted")
	}
	// Days past what a Duration holds would wrap around into a short or negative one.
	for _, in := range []string{"106752d", "213504d"} {
		if d, err := ParseDuration(in); err == nil {
			t.Errorf("ParseDuration(%q) = %v, want an error", in, d)
		}
	}
	if _, err := ParseBytes("9000000000g"); err == nil {
		t.Error("a size past int64 accepted")
	}
	if FormatBytes(450<<20) != "450m" {
		t.Error(FormatBytes(450 << 20))
	}
}

func FuzzParseDeploy(f *testing.F) {
	f.Add([]byte(planExample))
	f.Fuzz(func(t *testing.T, b []byte) {
		d, err := ParseDeploy(b)
		if err != nil {
			return
		}
		for _, env := range append(d.EnvNames(), "") {
			if _, err := d.Specs(env); err != nil {
				t.Fatalf("valid file, Specs(%q) failed: %v", env, err)
			}
		}
	})
}

func TestParseMigrate(t *testing.T) {
	d, err := ParseDeploy([]byte(`
project: shop
envs: {prod: {server: https://deploy.example.com}}
services:
  server:
    port: 3000
    migrate:
      dockerfile: Dockerfile.migrate
      build: yarn build:migrate
      build_args: {NODE_ENV: production}
      command: [node, migrate.js]
      timeout: 5m
      memory: 512m
  worker:
    migrate:
      dockerfile: Dockerfile.migrate
  web:
    port: 80
`))
	if err != nil {
		t.Fatal(err)
	}
	m := d.MigrateSpec("server")
	if m == nil || m.Timeout != 5*time.Minute || m.Memory != 512<<20 || strings.Join(m.Command, " ") != "node migrate.js" || m.Image != "" {
		t.Errorf("server: %+v", m)
	}
	if s := d.Services["server"].Migrate; s.Build != "yarn build:migrate" || s.BuildArgs["NODE_ENV"] != "production" {
		t.Errorf("server build: %+v", s)
	}
	if m := d.MigrateSpec("worker"); m == nil || m.Timeout != 10*time.Minute || m.Memory != 256<<20 {
		t.Errorf("worker defaults: %+v", m)
	}
	if m := d.MigrateSpec("web"); m != nil {
		t.Errorf("web has no migrate block: %+v", m)
	}
}

func TestParseIndexNow(t *testing.T) {
	d, err := ParseDeploy([]byte(`
project: shop
envs:
  dev:  { server: https://deploy.example.net }
  prod: { server: https://deploy.example.com }
services:
  web:
    port: 8080
    domains: { prod: ['*.example.com', example.com, www.example.com], dev: [example.net] }
    indexnow: { key: 0123456789abcdef }
  docs:
    port: 8080
    domains: { prod: [docs.example.com, help.example.com], dev: [docs.example.net] }
    indexnow: { key: docs-key-1, sitemap: /sitemap-index.xml, host: help.example.com, envs: [prod] }
  api:
    port: 3000
    domains: { prod: [api.example.com] }
`))
	if err != nil {
		t.Fatal(err)
	}
	if n := d.IndexNowSpec("web", "prod"); n == nil || *n != (spec.IndexNow{Host: "example.com", Key: "0123456789abcdef", Sitemap: "/sitemap.xml"}) {
		t.Errorf("web prod: %+v", n)
	}
	if n := d.IndexNowSpec("web", "dev"); n == nil || n.Host != "example.net" {
		t.Errorf("web dev: %+v", n)
	}
	if n := d.IndexNowSpec("docs", "prod"); n == nil || *n != (spec.IndexNow{Host: "help.example.com", Key: "docs-key-1", Sitemap: "/sitemap-index.xml"}) {
		t.Errorf("docs prod: %+v", n)
	}
	if n := d.IndexNowSpec("docs", "dev"); n != nil {
		t.Errorf("docs is not submitted in dev: %+v", n)
	}
	if n := d.IndexNowSpec("api", "prod"); n != nil {
		t.Errorf("api has no indexnow block: %+v", n)
	}
	if n := d.IndexNowSpec("missing", "prod"); n != nil {
		t.Errorf("unknown service: %+v", n)
	}
	// nginx serves the key file where the block applies.
	for _, c := range []struct{ svc, env, key string }{{"web", "prod", "0123456789abcdef"}, {"docs", "prod", "docs-key-1"}, {"docs", "dev", ""}, {"api", "prod", ""}} {
		if s, err := d.Spec(c.svc, c.env); err != nil || s.IndexNowKey != c.key {
			t.Errorf("%s %s: key %q, %v", c.svc, c.env, s.IndexNowKey, err)
		}
	}
}

func TestParseIndexNowErrors(t *testing.T) {
	base := "project: p\nenvs: {prod: {server: https://x}, dev: {server: https://y}}\nservices:\n  a:\n"
	web := "    port: 1\n    domains: {prod: ['*.a.com', a.com], dev: [a.net]}\n"
	cases := map[string]string{
		"bad key":         web + "    indexnow: {key: 'abc\"; return 200'}",
		"short key":       web + "    indexnow: {key: abc}",
		"host off domain": web + "    indexnow: {key: abcdefgh, host: b.com, envs: [prod]}",
		"host other env":  web + "    indexnow: {key: abcdefgh, host: a.com}",
		"wildcard host":   web + "    indexnow: {key: abcdefgh, host: '*.a.com', envs: [prod]}",
		"unknown env":     web + "    indexnow: {key: abcdefgh, envs: [stage]}",
		"env no domains":  "    port: 1\n    domains: {prod: [a.com]}\n    indexnow: {key: abcdefgh, envs: [dev]}",
		"only wildcards":  "    port: 1\n    domains: {prod: ['*.a.com']}\n    indexnow: {key: abcdefgh}",
		"no domains":      "    port: 1\n    indexnow: {key: abcdefgh}",
		"no port":         "    indexnow: {key: abcdefgh}",
		"bad sitemap":     web + "    indexnow: {key: abcdefgh, sitemap: 'sitemap.xml'}",
		"unknown field":   web + "    indexnow: {key: abcdefgh, url: x}",
	}
	for name, tail := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseDeploy([]byte(base + tail)); err == nil {
				t.Fatal("expected error")
			}
		})
	}
	_, err := ParseDeploy([]byte(base + web + "    indexnow: {sitemap: /sitemap.xml}"))
	if err == nil || !regexp.MustCompile(`indexnow\.key is required, for example [0-9a-f]{32} `).MatchString(err.Error()) {
		t.Fatalf("a missing key should suggest one: %v", err)
	}
}
