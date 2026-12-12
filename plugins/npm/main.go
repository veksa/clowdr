// The npm plugin is clowdr's private npm registry at https://deploy.<domain>/npm/ and the
// Claude Code plugin marketplace built from it at /plugins/ (docs/npm.md, docs/plugins.md). Its
// tokens, packages and audit log are its own, in its volume; clowdrd only passes it the
// requests of its mounts and of its admin routes (/v1/x/npm/…).
//
//	clowctl plugin install npm
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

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
	var st *store.Store
	p.Run(func(ctx context.Context) error {
		if err := pluginsdk.Config(&cfg); err != nil {
			return fmt.Errorf("%s: %w", pluginsdk.EnvConfig, err)
		}
		var err error
		if st, err = store.Open(filepath.Join(data, "state.db")); err != nil {
			return err
		}
		h.Store = st
		go h.RunSweep(ctx)
		return nil
	})
	if st != nil {
		st.Close()
	}
}
