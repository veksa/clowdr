// The npm plugin is clowdr's private npm registry at https://deploy.<domain>/npm/ and the
// Claude Code plugin marketplace built from it at /plugins/ (docs/npm.md, docs/plugins.md). Its
// tokens, packages and audit log are its own, in its volume; clowdrd only passes it the
// requests of its mounts and of its admin routes (/v1/x/npm/…).
//
//	clowctl plugin install npm
package main

import (
	"context"
	"log"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/veksa/clowdr/internal/config"
	"github.com/veksa/clowdr/internal/npm"
	"github.com/veksa/clowdr/internal/store"
	"github.com/veksa/clowdr/pluginsdk"
)

var version = "dev"

func main() {
	var cfg config.NPMPluginConfig
	data := pluginsdk.DataDir()
	h := &npm.Handler{Dir: filepath.Join(data, "npm"), Log: slog.New(slog.NewTextHandler(os.Stderr, nil)),
		Config:      func() config.NPMConf { return cfg.NPM },
		Marketplace: func() config.MarketplaceConf { return cfg.Marketplace },
		Domain:      func() string { return os.Getenv(pluginsdk.EnvDomain) }}
	p := npm.Plugin(h, version)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if len(os.Args) == 1 { // not "manifest", which needs no state
		if err := pluginsdk.Config(&cfg); err != nil {
			log.Fatalf("%s: %v", pluginsdk.EnvConfig, err)
		}
		st, err := store.Open(filepath.Join(data, "state.db"))
		if err != nil {
			log.Fatal(err)
		}
		defer st.Close()
		h.Store = st
		go h.RunSweep(ctx)
	}
	if err := p.ListenAndServe(ctx); err != nil {
		log.Fatal(err)
	}
}
