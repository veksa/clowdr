package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/veksa/clowdr/internal/indexnow"
)

func TestExternalFindsTheCommandAfterGlobalFlags(t *testing.T) {
	root := newRoot(&app{})
	look := func(name string) (string, error) {
		if name == "clowctl-ota" {
			return "/bin/clowctl-ota", nil
		}
		return "", errors.New("not found")
	}
	bin, globals, rest, ok := external(root, []string{"-e", "prod", "--context=x", "ota", "publish", "-e", "dev"}, look)
	if !ok || bin != "/bin/clowctl-ota" || strings.Join(globals, " ") != "-e prod --context=x" || strings.Join(rest, " ") != "publish -e dev" {
		t.Fatalf("%q %q %q %v", bin, globals, rest, ok)
	}
	for _, args := range [][]string{{"deploy", "api"}, {"-e", "ota"}, {"nothing"}, {"help", "ota"}, {"../ota"}, {}} {
		if _, _, _, ok := external(root, args, look); ok {
			t.Errorf("%q ran an external command", args)
		}
	}
}

func TestExternalCommandGetsTheTarget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script")
	}
	h := newHarness(t)
	bin := filepath.Join(h.dir, "clowctl-ota")
	script := "#!/bin/sh\necho \"$CLOWDR_SERVER $CLOWDR_PROJECT $CLOWDR_ENV ${CLOWDR_TOKEN:+token} $*\"\nexit 3\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	a := &app{version: "test", out: &out, err: &out, indexNow: &indexnow.Notifier{}}
	root := newRoot(a)
	err := a.runExternal(context.Background(), root, bin, []string{"-e", "prod"}, []string{"publish", "--channel", "prod"})
	var code exitError
	if !errors.As(err, &code) || code != 3 {
		t.Fatalf("exit: %v", err)
	}
	if got := strings.TrimSpace(out.String()); got != h.srv.URL+" shop prod token publish --channel prod" {
		t.Fatalf("got %q", got)
	}
}
