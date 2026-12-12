package npm

import (
	"context"
	"time"

	"github.com/veksa/clowdr/pluginsdk"
)

// sweepEvery is how often retention runs.
const sweepEvery = 10 * time.Minute

// Plugin is the npm plugin of version around h (plugins/npm): the registry and marketplace on
// the mounts /npm/ and /plugins/, the token and audit routes as its admin routes.
func Plugin(h *Handler, version string) *pluginsdk.Plugin {
	// memory: two publishes at once (publishSlots), each holding its body (max_publish, 64 MB by
	// default), the decoded tarball and a gzip reader, over ~6 MB at rest; the reserve covers
	// the rest state and reads
	return &pluginsdk.Plugin{Name: "npm", Version: version,
		Description: "private npm registry at /npm/ and the Claude Code plugin marketplace at /plugins/",
		Public:      h, Admin: h.AdminHandler(), Mounts: []string{"/npm/", "/plugins/"}, Memory: 192 << 20, Reserve: 16 << 20, OnDemand: true}
}

// RunSweep runs retention at once and then every ten minutes until ctx ends: an on-demand
// plugin may run for less than ten minutes at a time.
func (h *Handler) RunSweep(ctx context.Context) {
	h.Sweep(ctx)
	t := time.NewTicker(sweepEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			h.Sweep(ctx)
		}
	}
}
