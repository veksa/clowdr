package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/veksa/clowdr/internal/release"
)

func (a *app) selfUpdateCmd() *cobra.Command {
	var version string
	cmd := &cobra.Command{
		Use:   "self-update",
		Short: "Replace clowctl with the latest release (or --version) from GitHub Releases",
		Long: `Downloads clowctl for this OS and architecture from GitHub Releases, checks its sha256
against the release's checksums.txt, whose ed25519 signature must match the key built into
clowctl, and replaces the running binary. The server is updated by
running install.sh again on it; it keeps the state and restarts clowdrd, nginx keeps serving.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			exe, err := os.Executable()
			if err != nil {
				return err
			}
			if p, err := filepath.EvalSymlinks(exe); err == nil {
				exe = p
			}
			if strings.HasPrefix(filepath.Base(exe), "clowdrd") {
				// On the server clowctl is a symlink to the daemon binary.
				return fmt.Errorf("%s is the server binary: update it with install.sh (%s)", exe, installLine(release.Base()+"/latest/download"))
			}
			src, err := release.Default(&http.Client{Timeout: 5 * time.Minute})
			if err != nil {
				return err
			}
			u := updater{src: src, goos: goruntime.GOOS, goarch: goruntime.GOARCH}
			v, err := u.update(cmd.Context(), exe, a.version, version)
			switch {
			case errors.Is(err, errUpToDate):
				fmt.Fprintf(a.out, "clowctl %s is the latest\n", a.version)
				return nil
			case err != nil:
				return err
			}
			fmt.Fprintf(a.out, "clowctl %s → %s\n", a.version, v)
			fmt.Fprintf(a.out, "server: %s\n", installLine(u.src.Base+"/download/"+v))
			return nil
		},
	}
	cmd.Flags().StringVar(&version, "version", "", "release tag, e.g. v0.3.0 (default: latest)")
	return cmd
}

var errUpToDate = errors.New("up to date")

type updater struct {
	src          release.Source
	goos, goarch string
}

// update installs release `want` ("" = latest) over exe and returns the installed version.
func (u updater) update(ctx context.Context, exe, current, want string) (string, error) {
	// A binary renamed away by a previous update on Windows.
	os.Remove(exe + ".old")
	if want == "" {
		latest, err := u.src.Latest(ctx)
		if err != nil {
			return "", err
		}
		want = latest
	}
	if strings.TrimPrefix(want, "v") == strings.TrimPrefix(current, "v") {
		return want, errUpToDate
	}
	sums, err := u.src.Sums(ctx, want)
	if err != nil {
		return "", err
	}
	name := ""
	for _, n := range u.assetNames() {
		if _, ok := sums.Of(n); ok {
			name = n
			break
		}
	}
	if name == "" {
		return "", fmt.Errorf("release %s has no clowctl for %s/%s", want, u.goos, u.goarch)
	}
	var bin bytes.Buffer
	if err := u.src.Fetch(ctx, sums, name, &bin); err != nil {
		return "", err
	}
	return want, replaceExecutable(exe, bin.Bytes())
}

func (u updater) assetNames() []string {
	n := fmt.Sprintf("clowctl_%s_%s", u.goos, u.goarch)
	if u.goos == "windows" {
		return []string{n + ".exe", n}
	}
	return []string{n}
}

// replaceExecutable writes bin next to exe and swaps it in. A running executable cannot be
// overwritten on Windows but can be renamed, so the old one moves to exe.old first.
func replaceExecutable(exe string, bin []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(exe), ".clowctl-update-*")
	if err != nil {
		return fmt.Errorf("cannot write next to %s: %w", exe, err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(bin); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o755); err != nil {
		return err
	}
	if goruntime.GOOS == "windows" {
		if err := os.Rename(exe, exe+".old"); err != nil {
			return err
		}
		if err := os.Rename(tmp.Name(), exe); err != nil {
			os.Rename(exe+".old", exe)
			return err
		}
		return nil
	}
	return os.Rename(tmp.Name(), exe)
}

// installLine is the command that installs or updates clowdrd from the release files at dir:
// install.sh refuses to run but as root.
func installLine(dir string) string {
	return "curl -fsSL " + dir + "/install.sh | sudo sh"
}
