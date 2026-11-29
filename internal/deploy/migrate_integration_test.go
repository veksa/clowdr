package deploy

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/veksa/clowdr/internal/config"
	"github.com/veksa/clowdr/internal/deploy/fake"
	"github.com/veksa/clowdr/internal/ingress"
	"github.com/veksa/clowdr/internal/runtime"
	"github.com/veksa/clowdr/internal/spec"
	"github.com/veksa/clowdr/internal/store"
)

// Migrate runs against a real docker engine: what the fake cannot prove is that the container
// really gets a read-only root with a writable /tmp, no capabilities and a non-root user, that
// its exit code and output come back, and that a timed-out run is killed and removed.
func TestMigrateRealDocker(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test (-short)")
	}
	d, err := runtime.New()
	if err != nil {
		t.Skip("no docker:", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	if _, err := d.Info(ctx); err != nil {
		t.Skip("docker is not reachable:", err)
	}

	var b [4]byte
	rand.Read(b[:])
	project := "mig" + hex.EncodeToString(b[:])
	image := MigrateImage(project, "server", "v1")
	t.Cleanup(func() {
		ctx := context.Background()
		cs, _ := d.Containers(ctx, runtime.LabelProject+"="+project)
		for _, c := range cs {
			d.ContainerRemove(ctx, c.ID)
		}
		d.NetworkRemove(ctx, NetworkName(project))
		d.ImageRemove(ctx, image)
	})
	// Root in the image, as most are: the run must drop to nobody.
	dockerCmd(t, `FROM busybox:1.37
CMD ["sh", "-c", "echo action=$CLOWDR_MIGRATE_ACTION uid=$(id -u) url=$DATABASE_URL; touch /tmp/ok && echo tmp-writable; touch /root-file 2>/dev/null && echo root-writable; grep CapEff /proc/self/status; case $MODE in fail) echo boom; exit 4;; hang) sleep 300;; esac"]
`, "build", "-q", "-t", image, "-")

	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	plat, _ := config.ParsePlatform([]byte(config.DefaultPlatform))
	e := New(d, st, func() *config.Platform { return plat }, &ingress.Controller{Dir: dir, Nginx: &fake.Nginx{}},
		slog.New(slog.NewTextHandler(io.Discard, nil)), Hooks{})
	if err := d.NetworkEnsure(ctx, NetworkName(project), map[string]string{runtime.LabelManaged: "1", runtime.LabelProject: project}); err != nil {
		t.Fatal(err)
	}
	run := func(mode string, timeout time.Duration) ([]string, error) {
		var out []string
		env := []string{"DATABASE_URL=postgres://app:topsecret1@db:5432/shop", "MODE=" + mode}
		err := e.runMigrate(ctx, project, "server", 1, spec.Migrate{Image: image, Timeout: timeout}, MigrateStatus, env,
			func(format string, a ...any) {
				if len(a) > 0 {
					if s, ok := a[0].(string); ok && strings.HasPrefix(format, "  |") {
						out = append(out, s)
					}
				}
			})
		return out, err
	}

	out, err := run("ok", time.Minute)
	if err != nil {
		t.Fatalf("%v\n%s", err, strings.Join(out, "\n"))
	}
	all := strings.Join(out, "\n")
	for _, want := range []string{"action=status", "uid=65534", "tmp-writable", "CapEff:\t0000000000000000"} {
		if !strings.Contains(all, want) {
			t.Errorf("output lacks %q:\n%s", want, all)
		}
	}
	if strings.Contains(all, "root-writable") || strings.Contains(all, "topsecret1") {
		t.Errorf("writable root or an unmasked secret:\n%s", all)
	}
	if !slices.ContainsFunc(out, func(l string) bool {
		return strings.Contains(l, "url=postgres://app:"+"<redacted>") || strings.Contains(l, "url=<redacted>")
	}) {
		t.Errorf("the database URL is not masked:\n%s", all)
	}

	out, err = run("fail", time.Minute)
	if !errors.Is(err, ErrMigrate) || !strings.Contains(err.Error(), "exited with code 4") || !strings.Contains(err.Error(), "boom") {
		t.Errorf("failing run: %v\n%s", err, strings.Join(out, "\n"))
	}

	start := time.Now()
	if _, err = run("hang", 2*time.Second); !errors.Is(err, ErrMigrate) || !strings.Contains(err.Error(), "did not finish within 2s") {
		t.Errorf("hanging run: %v", err)
	}
	if d := time.Since(start); d > 30*time.Second {
		t.Errorf("the timeout took %s", d)
	}
	if cs, _ := d.Containers(ctx, runtime.LabelProject+"="+project); len(cs) > 0 {
		t.Errorf("migrate containers left: %v", cs)
	}
}
