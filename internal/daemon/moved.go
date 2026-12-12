package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/veksa/clowdr/internal/analytics"
	"github.com/veksa/clowdr/internal/config"
	"github.com/veksa/clowdr/internal/monitor"
	"github.com/veksa/clowdr/internal/plugin"
	"github.com/veksa/clowdr/internal/store"
)

// Before 0.10.0 clowdrd served the npm registry and product analytics itself. Since, the npm
// and analytics plugins do. moveToPlugins hands what an older clowdrd kept to them, once, at
// start: the data goes into the plugin's volume, databases copied and other files hard-linked
// (no copy on one file system; their writers replace them, never write into them), and the
// plugin is installed, or restarted when it was. clowdrd keeps its own copy, untouched, so a
// rollback to an older clowdrd still serves it as it was before the move; what either side
// writes after the move stays on that side.

// move is one plugin's data of an older clowdrd.
type move struct {
	plugin string
	what   string
	// pending returns what is to move (recorded as moved), "" when nothing is.
	pending func() (string, error)
	// seed writes it into the plugin's volume, dir.
	seed func(dir string) error
}

// moves are the data of an older clowdrd that plugins take over; started is when this clowdrd
// started, before it collected any line. Analytics the plugin reads back from the first start
// that tried to move them: since then no clowdrd indexed the records.
func moves(st *store.Store, stateDir string, started time.Time) []move {
	anDir := filepath.Join(stateDir, "analytics")
	anSince := func() (time.Time, error) { return st.MovingSince("analytics", started) }
	return []move{
		{plugin: "npm", what: "the npm registry", pending: st.NPMDigest,
			seed: func(dir string) error { return seedNPM(st, stateDir, dir) }},
		{plugin: "analytics", what: "product analytics",
			pending: func() (string, error) {
				es, err := os.ReadDir(anDir)
				if errors.Is(err, fs.ErrNotExist) || err == nil && len(es) == 0 {
					return "", nil
				}
				if err != nil {
					return "", err
				}
				since, err := anSince()
				return since.Format(time.RFC3339), err
			},
			seed: func(dir string) error {
				since, err := anSince()
				if err != nil {
					return err
				}
				return seedAnalytics(anDir, filepath.Join(dir, "analytics"), since)
			}},
	}
}

// markMoveStart records, before this clowdrd collects any line, that analytics of an older
// clowdrd are to move from started on: the move runs later, and a clowdrd stopped before it would
// otherwise leave the records of its run to nobody.
func markMoveStart(st *store.Store, stateDir string, started time.Time) error {
	es, err := os.ReadDir(filepath.Join(stateDir, "analytics"))
	if err != nil || len(es) == 0 {
		return nil
	}
	_, err = st.MovingSince("analytics", started)
	return err
}

// moveToPlugins runs the moves; one that fails is returned as a warning, with its plugin in
// failed, and tried again (settle), the others go on.
func moveToPlugins(ctx context.Context, st *store.Store, stateDir string, started time.Time, plugins *plugin.Host, plat *config.Platform, log *slog.Logger) (warnings, failed []string) {
	for _, m := range moves(st, stateDir, started) {
		if err := moveToPlugin(ctx, st, m, plugins, plat, log); err != nil {
			log.Error("data of an older clowdrd is not in its plugin: it is not served", "plugin", m.plugin, "err", err)
			warnings = append(warnings, fmt.Sprintf("%s of an older clowdrd did not move into the %s plugin, so it is not served: %v (tried again in a few minutes, then hourly, and at every start of clowdrd; journalctl -u clowdrd)", m.what, m.plugin, err))
			failed = append(failed, m.plugin)
		}
	}
	return warnings, failed
}

// changedSinceMove warns of a registry that changed in clowdrd's own state after it moved into
// the npm plugin: an older clowdrd ran since (a rollback) and took publishes the plugin never
// gets, as a move is done once. Analytics need no such check: the plugin reads back the streams
// from where it stopped.
func changedSinceMove(st *store.Store) []string {
	moved, err := st.Moved("npm")
	if err != nil || moved == "" {
		return nil
	}
	if now, err := st.NPMDigest(); err != nil || now == "" || now == moved {
		return nil
	}
	return []string{"the npm registry in clowdrd's own state changed after it moved into the npm plugin: an older clowdrd ran since, and what was published to it then is not in the plugin. Publish those versions again, or, when the plugin took nothing new since, clowctl plugin rm npm --purge and restart clowdrd to move the registry again (docs/plugin-host.md, rolling back)"}
}

// movePending reports whether data of an older clowdrd is still to move into plugin name.
func movePending(st *store.Store, stateDir string, started time.Time, name string) bool {
	for _, m := range moves(st, stateDir, started) {
		if m.plugin != name {
			continue
		}
		if moved, err := st.Moved(name); err != nil || moved != "" {
			return false
		}
		what, err := m.pending()
		return err == nil && what != ""
	}
	return false
}

// moveToPlugin returns an error when there was something to move and it did not all go.
func moveToPlugin(ctx context.Context, st *store.Store, m move, plugins *plugin.Host, plat *config.Platform, log *slog.Logger) error {
	moved, err := st.Moved(m.plugin)
	if err != nil {
		return err
	}
	what, err := m.pending()
	if err != nil || what == "" {
		return err
	}
	if moved != "" {
		// moved once: again only when it changed since (an older clowdrd ran) and the plugin
		// was removed with its data to take it over
		if _, err := st.Plugin(m.plugin); err == nil || what == moved {
			return nil
		}
	}
	log.Info("moving data of an older clowdrd into its plugin", "plugin", m.plugin)
	seeded, err := plugins.Seed(ctx, m.plugin, plugin.OfficialUser, plugin.OfficialUser, m.seed)
	if errors.Is(err, plugin.ErrOwnData) {
		return fmt.Errorf("%w: it ran before the data moved and was not overwritten; to serve the older data instead, clowctl plugin rm %s --purge and restart clowdrd", err, m.plugin)
	}
	if err != nil {
		return err
	}
	if moved != "" && !seeded {
		// removed without its data: its volume still holds the earlier move, which a new move
		// cannot go over. Neither installed again nor marked: changedSinceMove keeps saying so.
		log.Warn("the plugin's volume holds the earlier move: remove the plugin with its data (--purge) to move again", "plugin", m.plugin)
		return nil
	}
	if _, err := st.Plugin(m.plugin); err == nil {
		// one filled at an earlier start has served it since: nothing to restart for
		if seeded {
			if _, err := plugins.Restart(ctx, m.plugin); err != nil {
				return fmt.Errorf("restart the %s plugin: %w", m.plugin, err)
			}
		}
	} else {
		c, ok := plat.DeclaredPlugins()[m.plugin]
		if !ok {
			c, _ = plat.OfficialConfig(m.plugin)
		}
		p, err := declared(m.plugin, c)
		if err != nil {
			return err
		}
		if err := plugins.Ensure(ctx, p); err != nil {
			return fmt.Errorf("install the %s plugin: %w", m.plugin, err)
		}
	}
	if err := st.MarkMoved(m.plugin, what); err != nil {
		return err
	}
	log.Info("the plugin serves the data of the older clowdrd now", "plugin", m.plugin)
	return nil
}

// diskFree and sameDisk are the host's (variables for tests).
var (
	diskFree = monitor.DiskFree
	sameDisk = monitor.SameDisk
)

// roomFor checks that dst's disk has room for what linkTree(src, dst, mustCopy) copies, and extra
// more: the files mustCopy names, or all of them on another disk, where links do not reach. It
// leaves the disk at least as free as a push needs (lowDisk), so a move never fills it.
func roomFor(src, dst string, mustCopy func(path string) bool, extra int64) error {
	free, total, ok := diskFree(dst)
	if !ok || total == 0 {
		return nil
	}
	same := sameDisk(src, dst)
	need := extra
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) && path == src {
			return filepath.SkipDir
		}
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		if !same || (mustCopy != nil && mustCopy(path)) {
			fi, err := d.Info()
			if err != nil {
				return err
			}
			need += fi.Size()
		}
		return nil
	})
	if err != nil {
		return err
	}
	keep := max(256<<20, total/50)
	if free-need < keep {
		return fmt.Errorf("the move needs about %s on the disk, which has %s free and must keep %s: free some (clowctl gc, old images and logs) and it is tried again", config.FormatBytes(need), config.FormatBytes(free), config.FormatBytes(keep))
	}
	return nil
}

// seedAnalytics writes the analytics of an older clowdrd (from) into to, the folder of the
// plugin's manager: every project's state.db copied, its rollups linked. The plugin reads the
// streams back from started on, when this clowdrd began to collect records nobody indexed.
func seedAnalytics(from, to string, started time.Time) error {
	isDB := func(path string) bool { return filepath.Base(path) == "state.db" }
	if err := roomFor(from, filepath.Dir(to), isDB, 0); err != nil {
		return err
	}
	if err := linkTree(from, to, isDB); err != nil {
		return err
	}
	t := started.Add(-time.Minute).UTC().Format(time.RFC3339Nano) + "\n"
	return os.WriteFile(filepath.Join(to, analytics.FollowedFile), []byte(t), 0o640)
}

// seedNPM writes the registry of st and stateDir into dir, the npm plugin's volume.
func seedNPM(st *store.Store, stateDir, dir string) error {
	db := filepath.Join(dir, "state.db")
	tmp := db + ".moving"
	// the export is at most clowdrd's state.db
	fi, err := os.Stat(filepath.Join(stateDir, "state.db"))
	if err != nil {
		return err
	}
	if err := roomFor(filepath.Join(stateDir, "npm"), dir, nil, fi.Size()); err != nil {
		return err
	}
	if err := st.ExportNPM(tmp); err != nil {
		return fmt.Errorf("copy the registry's state: %w", err)
	}
	if err := linkTree(filepath.Join(stateDir, "npm"), filepath.Join(dir, "npm"), nil); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("move the registry's files: %w", err)
	}
	return os.Rename(tmp, db)
}

// linkTree makes every file under src a file of the same path under dst: a hard link, or a copy
// where links do not reach or where mustCopy says so. A file dst already has is left as it is.
func linkTree(src, dst string, mustCopy func(path string) bool) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) && path == src {
			return filepath.SkipDir // an older clowdrd that never stored a file
		}
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		to := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(to, 0o755)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if _, err := os.Lstat(to); err == nil {
			return nil
		}
		if (mustCopy == nil || !mustCopy(path)) && os.Link(path, to) == nil {
			return nil
		}
		return copyFile(path, to)
	})
}

func copyFile(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := to + ".copying"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, to)
}
