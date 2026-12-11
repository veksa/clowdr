// Command clowdr is both the server and the CLI: installed as `clowdrd` it runs the daemon,
// under any other name (`clowctl`) it is the client.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/veksa/clowdr/internal/cli"
	"github.com/veksa/clowdr/internal/config"
	"github.com/veksa/clowdr/internal/daemon"
)

// version is set by the release build (-ldflags "-X main.version=v0.1.0").
var version = "dev"

func main() {
	name := strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe")
	if strings.HasPrefix(name, "clowdrd") {
		os.Exit(runDaemon(os.Args[1:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "daemon" {
		os.Exit(runDaemon(os.Args[2:]))
	}
	os.Exit(cli.Execute(version))
}

func runDaemon(args []string) int {
	fs := flag.NewFlagSet("clowdrd", flag.ExitOnError)
	o := daemon.Options{Version: version}
	fs.StringVar(&o.PlatformPath, "config", config.DefaultPlatformPath, "platform config")
	fs.StringVar(&o.StateDir, "state-dir", "/var/lib/clowdr", "state directory")
	fs.StringVar(&o.Containerd, "containerd", "/run/containerd/containerd.sock", "containerd socket used by docker")
	fs.StringVar(&o.TLSListen, "tls-listen", ":7443", "HTTPS listen address when no domain is configured")
	fs.StringVar(&o.RegistryDir, "registry-dir", "", "development: keep pushed blobs in a directory instead of containerd")
	fs.Func("plugin-dev", "development: run plugin `name=/path/to.sock` from a socket instead of its container (repeatable)", func(v string) error {
		name, sock, ok := strings.Cut(v, "=")
		if !ok || name == "" || !filepath.IsAbs(sock) {
			return fmt.Errorf("want name=/absolute/path.sock")
		}
		if o.PluginDev == nil {
			o.PluginDev = map[string]string{}
		}
		o.PluginDev[name] = sock
		return nil
	})
	debug := fs.Bool("debug", false, "debug logging")
	showVersion := fs.Bool("version", false, "print version")
	defaultConfig := fs.Bool("default-config", false, "print the default platform config (install.sh)")
	fs.Parse(args)
	// Anything left after the flags is a mistake (`clowdrd version`, `clowdrd --debug start`):
	// refuse it instead of starting the daemon and writing default config.
	if fs.NArg() == 1 && fs.Arg(0) == "version" {
		*showVersion = true
	} else if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "clowdrd: unexpected argument %q\n", fs.Arg(0))
		fs.Usage()
		return 2
	}
	if *showVersion {
		fmt.Println(version)
		return 0
	}
	if *defaultConfig {
		fmt.Print(config.DefaultPlatform)
		return 0
	}
	level := slog.LevelInfo
	if *debug {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := daemon.Run(ctx, o, log); err != nil {
		log.Error("clowdrd stopped", "err", err)
		return 1
	}
	return 0
}
