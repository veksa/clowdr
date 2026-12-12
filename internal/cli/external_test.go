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
	// every global flag that takes a value, long or short, skips its value
	bin, globals, _, ok = external(root, []string{"--env", "prod", "-p", "shop", "--project", "shop", "--context", "x", "-o", "json", "--output", "json", "ota"}, look)
	if !ok || bin != "/bin/clowctl-ota" || len(globals) != 12 {
		t.Fatalf("%q %q %v", bin, globals, ok)
	}
	for _, args := range [][]string{{"deploy", "api"}, {"-e", "ota"}, {"--context", "ota"}, {"nothing"}, {"help", "ota"}, {"../ota"}, {}} {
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
	a := &app{version: "test", out: &out, err: &out}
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

func TestPlainTextDropsTerminalControls(t *testing.T) {
	in := "ok\x1b]52;c;ZXZpbA==\x07 done\x1b[2J\u009b1m\n\tnext\r\n"
	if got := plainText(in); got != "ok]52;c;ZXZpbA== done[2J1m\n\tnext\n" {
		t.Fatalf("%q", got)
	}
	// a carriage return writes over what came before; bidi controls show text in another order
	if got := plainText("all fine\rhidden \u202egnp.exe\u2066x\u2069"); got != "all finehidden gnp.exex" {
		t.Fatalf("%q", got)
	}
	var out strings.Builder
	w := plainWriter{&out}
	if n, err := w.Write([]byte("a\x1b[2Jb")); n != 6 || err != nil || out.String() != "a[2Jb" {
		t.Fatalf("writer: %d %v %q", n, err, out.String())
	}
}
