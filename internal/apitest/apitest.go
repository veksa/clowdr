// Package apitest runs the clowdrd API in-process with in-memory docker and nginx, for tests
// of API clients such as clowctl.
package apitest

import (
	"context"
	"crypto/x509"
	"io"
	stdlog "log"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/veksa/clowdr/internal/analytics"
	"github.com/veksa/clowdr/internal/api"
	"github.com/veksa/clowdr/internal/auth"
	"github.com/veksa/clowdr/internal/config"
	"github.com/veksa/clowdr/internal/deploy"
	"github.com/veksa/clowdr/internal/deploy/fake"
	"github.com/veksa/clowdr/internal/ingress"
	"github.com/veksa/clowdr/internal/logs"
	"github.com/veksa/clowdr/internal/monitor"
	"github.com/veksa/clowdr/internal/npm"
	"github.com/veksa/clowdr/internal/plugin"
	"github.com/veksa/clowdr/internal/registry"
	"github.com/veksa/clowdr/internal/store"
)

type Server struct {
	URL        string
	AdminToken string
	API        *api.Server
	Docker     *fake.Docker
	Prober     fake.Prober
	Store      *store.Store
	Logs       *logs.Store
	Events     *monitor.Events
	Analytics  *analytics.Manager
	Dir        string
	// Cert is the self-signed certificate of a NewTLS server.
	Cert *x509.Certificate
}

func New(t testing.TB) *Server { return start(t, false) }

// NewTLS serves over HTTPS with a self-signed certificate, like clowdrd without a domain.
func NewTLS(t testing.TB) *Server { return start(t, true) }

func start(t testing.TB, tls bool) *Server {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	plat, err := config.ParsePlatform([]byte(config.DefaultPlatform))
	if err != nil {
		t.Fatal(err)
	}
	plat.NPM.Publish = true // clients' tests publish to the registry
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ls := &logs.Store{BufDir: filepath.Join(dir, "buf"), DataDir: filepath.Join(dir, "logs"), Log: log}
	if err := ls.Open(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ls.Close() })

	d := fake.NewDocker()
	prober := fake.Prober{D: d, Sick: map[string]bool{}}
	events := &monitor.Events{Logs: ls}
	eng := deploy.New(d, st, func() *config.Platform { return plat }, &ingress.Controller{Dir: filepath.Join(dir, "nginx"), Nginx: &fake.Nginx{}}, log, deploy.Hooks{
		Prober:     prober,
		CertExists: func(string) bool { return false },
		OnEvent: func(ctx context.Context, project, service, kind string, failed bool, msg string) {
			sev := monitor.Info
			if failed {
				sev = monitor.Error
			}
			events.Emit(ctx, monitor.Event{Project: project, Service: service, Kind: kind, Severity: sev, Message: msg}, "")
		},
	})

	s := &api.Server{Store: st, Engine: eng, Log: log, Version: "test", RegistryKind: "fs", Logs: ls, Events: events, StateDir: dir}
	s.Registry = &registry.Handler{
		Store: &registry.FSStore{Dir: filepath.Join(dir, "registry")}, Owners: st,
		Authorize: s.RegistryAuthorize, Log: log,
		OnTag: func(_ context.Context, repo, tag string, _ registry.Descriptor) {
			d.AddImage(registry.ImagePrefix + repo + ":" + tag)
		},
	}
	// Plugins never answer in-memory docker: installs fail fast.
	run, err := os.MkdirTemp("", "cp") // unix socket paths are short
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(run) })
	// The npm plugin runs in-process, as a developer plugin on a socket, with the server's store.
	NPM := &npm.Handler{Store: st, Dir: filepath.Join(dir, "npm"), Log: log,
		Config: func() config.NPMConf { return plat.NPM }}
	npmSock := filepath.Join(run, "npm-dev.sock")
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- npm.Plugin(NPM, "test").Serve(ctx, npmSock) }()
	t.Cleanup(func() { cancel(); <-served })
	// So does the analytics plugin, reading the server's log store itself; tests hand it
	// records with Analytics.OnLine.
	am := &analytics.Manager{Dir: filepath.Join(dir, "analytics"), Logs: analytics.StoreLogs{Store: ls}, Log: log}
	t.Cleanup(am.Close)
	anSock := filepath.Join(run, "an-dev.sock")
	anServed := make(chan error, 1)
	go func() { anServed <- analytics.Plugin(am, "test").Serve(ctx, anSock) }()
	t.Cleanup(func() { cancel(); <-anServed })
	s.Plugins = &plugin.Host{Docker: d, Store: st, Log: log, RunDir: run, Wait: 2 * time.Second, Streams: ls,
		Dev: map[string]string{"npm": npmSock, "analytics": anSock}}
	s.Plugins.Start(ctx)
	srv := httptest.NewUnstartedServer(s.Handler())
	srv.Config.ErrorLog = stdlog.New(io.Discard, "", 0) // rejected TLS handshakes are expected in tests
	if tls {
		srv.StartTLS()
	} else {
		srv.Start()
	}
	t.Cleanup(srv.Close)
	secret, tok := auth.New("", "", "bootstrap", true)
	if err := st.PutToken(tok); err != nil {
		t.Fatal(err)
	}
	return &Server{URL: srv.URL, AdminToken: secret, API: s, Docker: d, Prober: prober, Store: st, Logs: ls, Events: events, Analytics: am, Dir: dir, Cert: srv.Certificate()}
}

// Project creates a project with its allowed domains and returns a token for it.
func (s *Server) Project(t testing.TB, name string, domains ...string) string {
	t.Helper()
	ctx := context.Background()
	admin := api.NewClient(s.URL, s.AdminToken, "")
	if err := admin.Do(ctx, "POST", "/v1/projects", api.ProjectRequest{Name: name, Domains: domains}, nil); err != nil {
		t.Fatal(err)
	}
	var tr api.TokenResponse
	if err := admin.Do(ctx, "POST", "/v1/tokens", api.TokenRequest{Project: name, Env: "prod"}, &tr); err != nil {
		t.Fatal(err)
	}
	return tr.Token
}
