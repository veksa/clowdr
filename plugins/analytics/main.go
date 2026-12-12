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
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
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
		Retention: func() time.Duration { return cfg.Retention.D() }, // 0: the manager's default
		RollupCache: func() int64 {
			if cfg.RollupCache > 0 {
				return int64(cfg.RollupCache)
			}
			return analytics.PluginRollupCache
		},
		AllowPrivate: func() []string { return cfg.AllowPrivate }}
	p := analytics.Plugin(m, version)
	started := false
	p.Run(func(ctx context.Context) error {
		if err := pluginsdk.Config(&cfg); err != nil {
			return fmt.Errorf("%s: %w", pluginsdk.EnvConfig, err)
		}
		started = true
		go m.Run(ctx)
		go streams.Follow(ctx, m)
		return nil
	})
	if started {
		m.Close()
	}
}
