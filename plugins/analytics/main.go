// The analytics plugin is clowdr's product analytics (docs/analytics.md): it follows the
// analytics records the services print, which clowdrd keeps in their streams, and keeps per
// project an index, daily rollups, an archive in the project's S3 bucket, a daily digest and
// install notifications in its Telegram chat. clowctl analytics talks to its project routes
// (/v1/projects/<project>/x/analytics/…).
//
//	clowctl plugin install analytics
package main

import (
	"context"
	"log"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/veksa/clowdr/internal/analytics"
	"github.com/veksa/clowdr/internal/config"
	"github.com/veksa/clowdr/pluginsdk"
)

var version = "dev"

func main() {
	var cfg config.AnalyticsPluginConfig
	lg := slog.New(slog.NewTextHandler(os.Stderr, nil))
	streams := &analytics.HostLogs{Host: &pluginsdk.Host{}, Log: lg}
	m := &analytics.Manager{Dir: filepath.Join(pluginsdk.DataDir(), "analytics"), Log: lg, Logs: streams,
		Retention: func() time.Duration {
			if cfg.Retention > 0 {
				return cfg.Retention.D()
			}
			return 35 * 24 * time.Hour
		},
		RollupCache: func() int64 {
			if cfg.RollupCache > 0 {
				return int64(cfg.RollupCache)
			}
			return analytics.PluginRollupCache
		},
		AllowPrivate: func() []string { return cfg.AllowPrivate }}
	p := analytics.Plugin(m, version)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if len(os.Args) == 1 { // not "manifest", which needs no state
		if err := pluginsdk.Config(&cfg); err != nil {
			log.Fatalf("%s: %v", pluginsdk.EnvConfig, err)
		}
		defer m.Close()
		go m.Run(ctx)
		go streams.Follow(ctx, m)
	}
	if err := p.ListenAndServe(ctx); err != nil {
		log.Fatal(err)
	}
}
