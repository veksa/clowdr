package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/veksa/clowdr/pluginsdk"
)

// auditPlugin is a plugin with every hook, run in-process as a developer plugin of the server.
func auditPlugin(t *testing.T, h *harness) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("unix sockets")
	}
	dir, err := os.MkdirTemp("", "hk") // unix socket paths are short
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "audit.sock")
	p := &pluginsdk.Plugin{Name: "audit", Version: "1",
		Prepare: func(_ context.Context, s pluginsdk.Service) (pluginsdk.Prepared, error) {
			var c struct{ Level int }
			json.Unmarshal(s.Config, &c)
			if c.Level > 3 {
				return pluginsdk.Prepared{}, errors.New("level goes up to 3")
			}
			return pluginsdk.Prepared{Routes: []pluginsdk.HookRoute{{Path: "/audit.txt", Exact: true}}}, nil
		},
		Live: func(_ context.Context, r pluginsdk.Release, out io.Writer) error {
			fmt.Fprintf(out, "checked %s/%s r%d on %s rollback=%v %s\n", r.Project, r.Name, r.ID, strings.Join(r.Domains, ","), r.Rollback, r.Config)
			return nil
		},
		CLI: func(_ context.Context, c pluginsdk.CLICall, stdout, stderr io.Writer) int {
			fmt.Fprintf(stdout, "args %s of %s, %d services\n", strings.Join(c.Args, " "), c.Project, len(c.Services))
			fmt.Fprintln(stderr, "to stderr")
			return 3
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- p.Serve(ctx, sock) }()
	t.Cleanup(func() { cancel(); <-done })
	host := h.srv.API.Plugins
	host.Dev = map[string]string{"audit": sock}
	host.Start(ctx)
}

func TestDeployRunsThePluginsHooks(t *testing.T) {
	h := newHarness(t)
	auditPlugin(t, h)
	deployYML := strings.Replace(shopDeploy, "    memory: 32m\n", "    memory: 32m\n    plugins:\n      audit: { level: 2 }\n", 1)
	if err := os.WriteFile(filepath.Join(h.dir, "deploy.yml"), []byte(deployYML), 0o644); err != nil {
		t.Fatal(err)
	}
	h.ok("project", "create", "shop", "--domains", "shop.example.com")

	out := h.ok("deploy")
	contains(t, out, "✓ web r1 live", `audit: checked shop/web r1 on shop.example.com rollback=false {"level":2}`)
	// the route the plugin claimed is in nginx and goes with the release
	routes := h.ok("routes")
	contains(t, routes, "location = /audit.txt {", "/_plugin/shop/audit/audit.txt;")

	if out := h.ok("deploy", "--no-hooks"); strings.Contains(out, "audit: checked") {
		t.Fatalf("--no-hooks ran the hook:\n%s", out)
	}
	contains(t, h.ok("rollback", "web"), "audit: checked shop/web r3 on shop.example.com rollback=true")

	// the plugin refuses its block: the deploy does not happen
	if err := os.WriteFile(filepath.Join(h.dir, "deploy.yml"), []byte(strings.Replace(deployYML, "level: 2", "level: 9", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, errOut, err := h.run("deploy"); err == nil || !strings.Contains(err.Error()+errOut, "plugins.audit: level goes up to 3") {
		t.Fatalf("deploy with a refused block: %v\n%s", err, errOut)
	}

	// a block for a plugin the server does not run
	if err := os.WriteFile(filepath.Join(h.dir, "deploy.yml"), []byte(strings.Replace(deployYML, "audit:", "nope:", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, errOut, err := h.run("deploy"); err == nil || !strings.Contains(err.Error()+errOut, "plugin nope does not run on this server") {
		t.Fatalf("deploy with an unknown plugin: %v\n%s", err, errOut)
	}
}

func TestPluginCommandRunsInThePlugin(t *testing.T) {
	h := newHarness(t)
	auditPlugin(t, h)
	h.ok("project", "create", "shop", "--domains", "shop.example.com")
	var out bytes.Buffer
	a := &app{version: "test", out: &out, err: &out}
	root := newRoot(a)
	name, globals, rest, ok := pluginCommand(root, []string{"-e", "prod", "audit", "run", "--deep"})
	if !ok || name != "audit" {
		t.Fatalf("%q %v", name, ok)
	}
	err := a.runPlugin(context.Background(), root, name, globals, rest)
	var code exitError
	if !errors.As(err, &code) || code != 3 {
		t.Fatalf("exit: %v", err)
	}
	if got := out.String(); got != "args run --deep of shop, 0 services\nto stderr\n" {
		t.Fatalf("got %q", got)
	}
	if _, _, _, ok := pluginCommand(root, []string{"deploy"}); ok {
		t.Fatal("clowctl's own command went to a plugin")
	}
	err = a.runPlugin(context.Background(), root, "nope", nil, nil)
	if err == nil || !strings.Contains(err.Error(), `unknown command "nope"`) {
		t.Fatalf("a plugin that is not there: %v", err)
	}
}
