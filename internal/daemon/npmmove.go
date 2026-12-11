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

	"github.com/veksa/clowdr/internal/config"
	"github.com/veksa/clowdr/internal/plugin"
	"github.com/veksa/clowdr/internal/store"
)

// Before 0.10.0 clowdrd served the npm registry itself, from buckets of its state and the files
// under <state>/npm. Since, the npm plugin serves it. moveNPM hands what an older clowdrd kept
// to the plugin, once, at start: its buckets go into the plugin's own state and its files into
// the plugin's volume as hard links (no copy on one file system), and the plugin is installed,
// or restarted when it was. clowdrd keeps its own copy, untouched, so a rollback to an older
// clowdrd still serves the registry as it was before the move; what either side writes after
// the move stays on that side.

// npmUser is the user the npm plugin's image runs as.
const npmUser = 65534

// moveNPM returns an error when there was something to move and it did not all go.
func moveNPM(ctx context.Context, st *store.Store, stateDir string, plugins *plugin.Host, plat *config.Platform, log *slog.Logger) error {
	digest, err := st.NPMDigest()
	if err != nil || digest == "" {
		return err
	}
	if moved, err := st.NPMMoved(); err != nil || moved != "" {
		return err
	}
	log.Info("moving the npm registry of an older clowdrd into the npm plugin")
	err = plugins.Seed(ctx, "npm", npmUser, npmUser, func(dir string) error { return seedNPM(st, stateDir, dir) })
	if err != nil {
		return err
	}
	c, ok := plat.DeclaredPlugins()["npm"]
	if !ok {
		c = config.InstallConf{Config: plat.LegacyNPM()}
	}
	if _, err := st.Plugin("npm"); err == nil {
		_, err = plugins.Restart(ctx, "npm")
		if err != nil {
			return fmt.Errorf("restart the npm plugin: %w", err)
		}
	} else {
		p, err := declared("npm", c)
		if err != nil {
			return err
		}
		if err := plugins.Ensure(ctx, p); err != nil {
			return fmt.Errorf("install the npm plugin: %w", err)
		}
	}
	if err := st.MarkNPMMoved(digest); err != nil {
		return err
	}
	log.Info("the npm registry is served by the npm plugin now")
	return nil
}

// seedNPM writes the registry of st and stateDir into dir, the npm plugin's volume: a state
// there from before is kept aside.
func seedNPM(st *store.Store, stateDir, dir string) error {
	db := filepath.Join(dir, "state.db")
	if _, err := os.Stat(db); err == nil {
		if err := os.Rename(db, db+".before-"+time.Now().UTC().Format("20060102T150405")); err != nil {
			return err
		}
	}
	tmp := db + ".moving"
	os.Remove(tmp)
	if err := st.ExportNPM(tmp); err != nil {
		return fmt.Errorf("copy the registry's state: %w", err)
	}
	if err := linkTree(filepath.Join(stateDir, "npm"), filepath.Join(dir, "npm")); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("move the registry's files: %w", err)
	}
	return os.Rename(tmp, db)
}

// linkTree makes every file under src a file of the same path under dst: a hard link, or a copy
// where links do not reach. A file dst already has is left as it is (names are content hashes).
func linkTree(src, dst string) error {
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
		if os.Link(path, to) == nil {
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
