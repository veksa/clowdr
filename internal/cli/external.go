package cli

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"

	"github.com/spf13/cobra"
)

// External commands: `clowctl ota publish` runs `clowctl-ota publish` from PATH when clowctl has
// no command ota, the way git runs git-<name>. A plugin ships its client side so; clowctl hands
// it the server and token it would use itself (docs/plugin-host.md).
const externalPrefix = "clowctl-"

// Environment an external command gets, besides clowctl's own.
const (
	envServer      = "CLOWDR_SERVER"
	envToken       = "CLOWDR_TOKEN"
	envFingerprint = "CLOWDR_FINGERPRINT"
	envProject     = "CLOWDR_PROJECT"
	envEnv         = "CLOWDR_ENV"
)

// valueFlags are the global flags that take a value: they may come before the command's name.
var valueFlags = map[string]bool{"-e": true, "--env": true, "-p": true, "--project": true, "--context": true, "-o": true, "--output": true}

// external finds the external command of args: the first word that is not a global flag or
// its value, when clowctl itself has no command of that name. It returns the binary, the global
// flags before the name and the arguments after it.
func external(root *cobra.Command, args []string, lookPath func(string) (string, error)) (bin string, globals, rest []string, ok bool) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if strings.HasPrefix(arg, "-") {
			if valueFlags[arg] {
				i++
			}
			continue
		}
		for _, c := range root.Commands() {
			if c.Name() == arg || c.HasAlias(arg) {
				return "", nil, nil, false
			}
		}
		if arg == "help" || arg == "completion" || strings.ContainsAny(arg, `/\`) {
			return "", nil, nil, false
		}
		bin, err := lookPath(externalPrefix + arg)
		if err != nil {
			return "", nil, nil, false
		}
		return bin, args[:i], args[i+1:], true
	}
	return "", nil, nil, false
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
