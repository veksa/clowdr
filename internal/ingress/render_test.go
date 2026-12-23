package ingress

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/veksa/clowdr/internal/spec"
)

var update = flag.Bool("update", false, "rewrite golden files")

func golden(t *testing.T, name, got string) {
	t.Helper()
	p := filepath.Join("testdata", name)
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("%v (run go test ./internal/ingress -update)", err)
	}
	if string(want) != got {
		t.Errorf("%s differs from golden file; got:\n%s", name, got)
	}
}

func ptr[T any](v T) *T { return &v }

func svc(s spec.Service) spec.Service { s.Defaults(); return s }

func TestRenderShop(t *testing.T) {
	views := []ServiceView{
		{Spec: svc(spec.Service{
			Name: "server", Port: 3000, Domains: []string{"api.example.com"},
			Routes: []spec.Route{{Path: "/ws", Timeout: 24 * time.Hour, Buffering: ptr(false)}},
		}), Targets: []string{"shop-server-r12-1:3000"}},
		{Spec: svc(spec.Service{
			Name: "landing", Port: 8080, Domains: []string{"example.com", "www.example.com"},
			MaxBody: ptr(int64(8 << 20)),
		}), Targets: []string{"shop-landing-r3-1:8080", "shop-landing-r3-2:8080"}},
		{Spec: svc(spec.Service{Name: "worker"})},
	}
	got, err := RenderProject("shop", views, Options{Syslog: true})
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "shop.conf", got)
}

func TestRenderSpecialCases(t *testing.T) {
	views := []ServiceView{
		// blog api routes /.well-known/ to web, video-style tls: direct + tus uploads.
		{Spec: svc(spec.Service{
			Name: "api", Port: 3000, Domains: []string{"api.example.org"},
			Routes: []spec.Route{
				{Path: "/.well-known/", Service: "web"},
				{Path: "/files/", MaxBody: ptr(int64(0)), Timeout: time.Hour, Buffering: ptr(false)},
				{Path: "/gone/", Service: "missing"},
				{Path: "/_ota/", Plugin: "ota", Timeout: time.Minute, MaxBody: ptr(int64(1 << 20))},
				{Path: "/0a1b2c3d4e.txt", Plugin: "indexnow", Exact: true},
			},
		}), Targets: []string{"blog-api-r1-1:3000"}},
		{Spec: svc(spec.Service{Name: "web", Port: 80})},
		{Spec: svc(spec.Service{
			Name: "stream", Port: 8000, TLS: spec.TLSDirect, IndexNowKey: "0123456789abcdef",
			Domains:    []string{"stream.example.org", "cdn.example.org"},
			NginxExtra: "add_header X-Frame-Options DENY;\nlocation /hls/ { add_header Cache-Control no-cache; proxy_pass http://blog__stream; }",
		}), Targets: []string{"blog-stream-r4-1:8000"}},
	}
	o := Options{HasCert: func(d string) bool { return d == "stream.example.org" }}
	got, err := RenderProject("blog", views, o)
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "blog.conf", got)
}

func TestProxyOnly(t *testing.T) {
	views := []ServiceView{
		{Spec: svc(spec.Service{Name: "web", Port: 80, Domains: []string{"example.com"}})},
		{Spec: svc(spec.Service{Name: "cdn", Port: 80, Domains: []string{"cdn.example.com"}, TLS: spec.TLSDirect})},
	}
	guard := "if ($clowdr_via_proxy = 0)"
	got, err := RenderProject("shop", views, Options{TrustedProxies: []string{"cloudflare"}})
	if err != nil {
		t.Fatal(err)
	}
	server := func(name string) string {
		s, _, _ := strings.Cut(got[strings.Index(got, "server_name "+name+";"):], "\n}\n")
		return s
	}
	web, cdn := server("example.com"), server("cdn.example.com")
	if !strings.Contains(web, guard) {
		t.Error("site behind the proxy is reachable directly")
	}
	if strings.Contains(cdn, guard) {
		t.Error("tls: direct site is limited to the proxy")
	}
	got, _ = RenderProject("shop", views, Options{})
	if strings.Contains(got, guard) {
		t.Error("guard without trusted proxies")
	}
	if strings.Contains(RenderMain(Options{}), "clowdr_via_proxy") {
		t.Error("geo without trusted proxies")
	}
}

func TestRenderMain(t *testing.T) {
	o := Options{
		Syslog: true, TrustedProxies: []string{"cloudflare"}, WorkerShutdownTimeout: 30 * time.Second,
		DeployHost: "deploy.example.com", HasCert: func(string) bool { return true },
	}
	golden(t, "nginx.conf", RenderMain(o))
	plain := RenderMain(Options{TrustedProxies: []string{"10.0.0.0/8"}, DeployHost: "deploy.x.com"})
	for _, want := range []string{"real_ip_header X-Forwarded-For", "access_log /dev/stdout", "return 503"} {
		if !strings.Contains(plain, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(plain, "listen 443") {
		t.Error("443 without a certificate")
	}
}

func TestCheckExtra(t *testing.T) {
	ok := []string{
		"add_header X 1;",
		"location /a { return 200 '}'; }",
		"# } comment\nadd_header a b;",
		"location /hls/ { proxy_pass http://p__stream; }",
		"location /api/ { proxy_pass http://p__api/v2/; }",
		"if ($http_x_a){ return 403; }",
		`add_header "X-A" "b c";`,
	}
	bad := []string{
		"} server { listen 80; server_name victim.com; }",
		"location /a {",
		"include /etc/passwd;",
		"location /x { alias /var/lib/clowdr/certs/; }",
		"location /k {alias /var/lib/clowdr/certs/;}",
		`location /k { "alias" /var/lib/clowdr/certs/; }`,
		"location /k { root /; }",
		"access_log /tmp/x;",
		"return 200 'x",
		"add_header X 1",
		"proxy_pass http://other__web;",
		"proxy_pass http://p-admin__web;",
		"proxy_pass http://169.254.169.254/;",
		"proxy_pass http://p__web/$uri;",
		"add_header X ${a};",
		"add_header {;",
		"mirror /m;",
		"add_header X a#; } location ~ ^/k { alias /var/lib/clowdr/certs/; } location /z { add_header Y b\n;",
		"add_header X a}; root /;",
		`add_header X a\; root /;`,
		`add_header X "a"b;`,
		`add_header X "a\"; root /; #";`,
	}
	for _, s := range ok {
		if err := checkExtra("p", s); err != nil {
			t.Errorf("%q: %v", s, err)
		}
	}
	for _, s := range bad {
		if err := checkExtra("p", s); err == nil {
			t.Errorf("%q accepted", s)
		}
	}
	_, err := RenderProject("p", []ServiceView{{Spec: spec.Service{Name: "a", Port: 1, Domains: []string{"a.com"}, NginxExtra: "}"}}}, Options{})
	if err == nil {
		t.Error("render accepted bad extra")
	}
}

func TestRenderUpstreamsHasNoSites(t *testing.T) {
	s := spec.Service{Name: "web", Port: 8080, Domains: []string{"shop.example.com"}}
	got := RenderUpstreams("shop", []ServiceView{{Spec: s, Targets: []string{"shop-web-r2-1:8080"}}})
	if strings.Contains(got, "server {") || strings.Contains(got, "server_name") {
		t.Fatalf("upstreams render a site:\n%s", got)
	}
	if !strings.Contains(got, "upstream shop__web {") || !strings.Contains(got, "server shop-web-r2-1:8080 resolve") {
		t.Fatalf("upstream missing:\n%s", got)
	}
	full, err := RenderProject("shop", []ServiceView{{Spec: s, Targets: []string{"shop-web-r2-1:8080"}}}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(full, got) {
		t.Fatalf("the project config does not start with the same upstreams:\n%s\n---\n%s", got, full)
	}
}

// A service that may sleep gets its requests through clowdrd, from its own domains and from
// another service's route; the others do not, nor does it once it is stopped.
func TestRenderSleepAfter(t *testing.T) {
	admin := svc(spec.Service{
		Name: "admin", Port: 3000, Domains: []string{"admin.example.com"}, SleepAfter: 15 * time.Minute,
		Health: spec.Health{Path: "/health"},
		Routes: []spec.Route{{Path: "/ws", Timeout: time.Hour, Buffering: ptr(false)}},
	})
	web := svc(spec.Service{Name: "web", Port: 80, Domains: []string{"example.com"}, Routes: []spec.Route{{Path: "/admin/", Service: "admin"}}})
	got, err := RenderProject("shop", []ServiceView{
		{Spec: admin, Targets: []string{"shop-admin-r1-1:3000", "shop-admin-r1-2:3000"}},
		{Spec: web, Targets: []string{"shop-web-r2-1:80"}},
	}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "sleep.conf", got)

	// In a switch nginx resolves the names of both releases: the next one may need them.
	switching := RenderUpstreams("shop", []ServiceView{{Spec: admin, Targets: []string{"shop-admin-r1-1:3000", "shop-admin-r2-1:3000"}, Switching: true}})
	if !strings.Contains(switching, "server shop-admin-r2-1:3000 resolve") {
		t.Fatalf("not resolved ahead of the switch:\n%s", switching)
	}

	stopped, err := RenderProject("shop", []ServiceView{{Spec: admin}}, Options{})
	if err != nil || strings.Contains(stopped, "__wake") {
		t.Fatalf("%v\n%s", err, stopped)
	}
	// No raw snippet can point at the upstream of clowdrd.
	web.NginxExtra = "location /x { proxy_pass http://shop__admin__wake; }"
	if _, err := RenderProject("shop", []ServiceView{{Spec: web, Targets: []string{"shop-web-r2-1:80"}}}, Options{}); err == nil {
		t.Fatal("proxy_pass to the wake upstream was accepted")
	}
}
