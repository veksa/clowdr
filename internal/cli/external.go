package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"unicode"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/veksa/clowdr/internal/api"
	"github.com/veksa/clowdr/internal/spec"
	"github.com/veksa/clowdr/pluginsdk"
)

// External commands: `clowctl ota publish` runs `clowctl-ota publish` from PATH when clowctl has
// no command ota, the way git runs git-<name>. A plugin ships its client side so; clowctl hands
// it the server and token it would use itself (docs/plugin-dev.md).
const externalPrefix = "clowctl-"

// Environment an external command gets, besides clowctl's own.
const (
	envServer      = "CLOWDR_SERVER"
	envToken       = "CLOWDR_TOKEN"
	envFingerprint = "CLOWDR_FINGERPRINT"
	envProject     = "CLOWDR_PROJECT"
	envEnv         = "CLOWDR_ENV"
)

// takesValue reports whether arg is a global flag of root that takes a value ("--env", "-e"),
// which may come before the command's name: the word after it is its value.
func takesValue(root *cobra.Command, arg string) bool {
	var f *pflag.Flag
	if name, ok := strings.CutPrefix(arg, "--"); ok {
		f = root.PersistentFlags().Lookup(name)
	} else if len(arg) == 2 {
		f = root.PersistentFlags().ShorthandLookup(arg[1:])
	}
	return f != nil && f.NoOptDefVal == ""
}

// commandWord finds the command of args: the first word that is not a global flag or its value.
// ok is false when clowctl itself has a command of that name, or there is none.
func commandWord(root *cobra.Command, args []string) (i int, ok bool) {
	for i = 0; i < len(args); i++ {
		arg := args[i]
		if strings.HasPrefix(arg, "-") {
			if takesValue(root, arg) {
				i++
			}
			continue
		}
		for _, c := range root.Commands() {
			if c.Name() == arg || c.HasAlias(arg) {
				return 0, false
			}
		}
		if arg == "help" || arg == "completion" || strings.ContainsAny(arg, `/\`) {
			return 0, false
		}
		return i, true
	}
	return 0, false
}

// external finds the external command of args, when clowctl itself has no command of that name.
// It returns the binary, the global flags before the name and the arguments after it.
func external(root *cobra.Command, args []string, lookPath func(string) (string, error)) (bin string, globals, rest []string, ok bool) {
	i, ok := commandWord(root, args)
	if !ok {
		return "", nil, nil, false
	}
	bin, err := lookPath(externalPrefix + args[i])
	if err != nil {
		return "", nil, nil, false
	}
	return bin, args[:i], args[i+1:], true
}

// pluginCommand finds the server plugin args name, when clowctl has no command of that name and
// there is no external command for it: clowctl <plugin> <args…> runs in the plugin
// (pluginsdk.CapCLI).
func pluginCommand(root *cobra.Command, args []string) (name string, globals, rest []string, ok bool) {
	i, ok := commandWord(root, args)
	if !ok || !spec.ValidName(args[i]) {
		return "", nil, nil, false
	}
	return args[i], args[:i], args[i+1:], true
}

// runPlugin runs clowctl <name> <args…> in the server plugin name, for the project clowctl
// resolves, and exits with its code.
func (a *app) runPlugin(ctx context.Context, root *cobra.Command, name string, globals, rest []string) error {
	if err := root.PersistentFlags().Parse(globals); err != nil {
		return err
	}
	if err := a.load(); err != nil {
		return err
	}
	t, err := a.target(true)
	if err != nil {
		return fmt.Errorf("unknown command %q: %w (clowctl help)", name, err)
	}
	code := 0
	var got bool
	err = t.client.NDJSON(ctx, "POST", api.Path("projects", t.project, "plugins", name, "cli"), api.PluginCLIRequest{Args: rest}, func(raw []byte) error {
		var f pluginsdk.CLIFrame
		if err := json.Unmarshal(raw, &f); err != nil {
			return err
		}
		io.WriteString(a.out, plainText(f.Out))
		io.WriteString(a.err, plainText(f.Err))
		if f.Exit != nil {
			code, got = *f.Exit, true
		}
		return nil
	})
	var se *api.StatusError
	if errors.As(err, &se) && se.Status == 404 {
		return fmt.Errorf("unknown command %q: clowctl has none, there is no clowctl-%s on PATH, and %s (clowctl help)", name, name, se.Message)
	}
	if err != nil {
		return err
	}
	if !got {
		return fmt.Errorf("plugin %s ended without an exit code", name)
	}
	if code != 0 {
		return exitError(code)
	}
	return nil
}

// runExternal runs an external command with the target clowctl resolves from the global flags,
// deploy.yml and the contexts. Without a server or token it still runs, with what there is: the
// command may need neither (help, a local build).
func (a *app) runExternal(ctx context.Context, root *cobra.Command, bin string, globals, rest []string) error {
	if err := root.PersistentFlags().Parse(globals); err != nil {
		return err
	}
	if err := a.load(); err != nil {
		return err
	}
	env := os.Environ()
	if t, err := a.target(false); err == nil {
		env = append(env, envServer+"="+t.client.Server, envToken+"="+t.client.Token, envFingerprint+"="+t.client.Fingerprint, envProject+"="+t.project)
	}
	env = append(env, envEnv+"="+a.env)
	cmd := exec.CommandContext(ctx, bin, rest...)
	cmd.Env = env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, a.out, a.err
	err := cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exitError(exit.ExitCode())
	}
	return err
}

// plainText drops the control characters of s but tab and line ends: what a plugin prints may
// not move the cursor, rewrite the terminal's title or clipboard, or hide a line it wrote.
func plainText(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		// control characters steer the terminal (escape sequences, a carriage return that writes
		// over a line); bidi controls show text in another order than it is
		if unicode.IsControl(r) || bidi(r) {
			return -1
		}
		return r
	}, s)
}

func bidi(r rune) bool {
	return r == 0x061C || r == 0x200E || r == 0x200F || (r >= 0x202A && r <= 0x202E) || (r >= 0x2066 && r <= 0x2069)
}

// plainWriter writes to w what plainText leaves of each write; a sequence split between two
// writes loses its escape character, which is what makes it act.
type plainWriter struct{ w io.Writer }

func (p plainWriter) Write(b []byte) (int, error) {
	if _, err := io.WriteString(p.w, plainText(string(b))); err != nil {
		return 0, err
	}
	return len(b), nil
}
