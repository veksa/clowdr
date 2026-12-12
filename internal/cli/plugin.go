package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os/exec"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/veksa/clowdr/internal/api"
	"github.com/veksa/clowdr/internal/config"
	"github.com/veksa/clowdr/internal/plugin"
	"github.com/veksa/clowdr/internal/registry"
	"github.com/veksa/clowdr/internal/spec"
	"github.com/veksa/clowdr/internal/store"
	"github.com/veksa/clowdr/pluginsdk"
)

// pluginCmd manages server plugins (docs/plugin-host.md).
func (a *app) pluginCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "plugin", Short: "Server plugins: install, upgrade, list, remove, restart, logs, history (admin)"}
	cmd.AddCommand(a.pluginInstallCmd(), a.pluginUpgradeCmd(), a.pluginHistoryCmd(), a.pluginLsCmd(), a.pluginRmCmd(), a.pluginRestartCmd(), a.pluginLogsCmd())
	return cmd
}

func (a *app) pluginTarget(ctx context.Context) (*target, error) {
	t, err := a.target(false)
	if err != nil {
		return nil, err
	}
	var v api.Version
	if err := t.client.Do(ctx, "GET", "/v1/version", nil, &v); err != nil {
		return nil, err
	}
	if slices.Contains(v.Features, api.FeaturePluginHost) {
		return t, nil
	}
	return nil, &notServed{"this server has no plugin host: " + updateServer}
}

func (a *app) pluginHistoryCmd() *cobra.Command {
	var n int
	cmd := &cobra.Command{
		Use:   "history [name]",
		Short: "What was done to the plugins, newest first: installs, upgrades, removals, restarts, by whom",
		Long: `What was done to the server's plugins, newest first: installs, upgrades, removals and
restarts, by which admin token or by clowdrd itself (an official plugin following clowdrd's
version, a plugin platform.yml declares), with the versions before and after and why it failed.
The server keeps the last 1000.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			t, err := a.pluginTarget(ctx)
			if err != nil {
				return err
			}
			q := url.Values{"n": {fmt.Sprint(n)}}
			if len(args) == 1 {
				q.Set("plugin", args[0])
			}
			var es []store.PluginEvent
			if err := t.client.Do(ctx, "GET", "/v1/plugins/history?"+q.Encode(), nil, &es); err != nil {
				return err
			}
			if a.json() {
				return a.printJSON(es)
			}
			w := a.table("TIME", "PLUGIN", "ACTION", "VERSION", "BY", "RESULT")
			for _, e := range es {
				v := e.To
				if e.From != "" && e.From != e.To {
					v = e.From + " → " + cmp.Or(e.To, "?")
				}
				result := "ok"
				if e.Error != "" {
					result = "failed: " + e.Error
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", e.Time.Local().Format("2006-01-02 15:04"), e.Plugin, e.Action, cmp.Or(v, "-"), e.By, result)
			}
			return w.Flush()
		},
	}
	cmd.Flags().IntVarP(&n, "n", "n", 50, "how many entries")
	return cmd
}

func (a *app) pluginUpgradeCmd() *cobra.Command {
	var image, push string
	var grants []string
	cmd := &cobra.Command{
		Use:   "upgrade <name> [--image <ref> | --push <local image>]",
		Short: "Upgrade an installed plugin, keeping its grants, environment and memory",
		Long: `Installs the plugin again from a new image, keeping its grants, environment and memory;
--grant adds capabilities its new version asks for. Without --image or --push it pulls the
reference it was installed from again (a moving tag such as :1). A plugin pinned to a digest
needs --image, a pushed one --push. If the new version does not come up, the old one runs on.

An official plugin follows clowdrd's version by itself; upgrade only tries again the move to
this clowdrd's version when it failed (clowctl platform status says so).`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			name := args[0]
			if image != "" && push != "" {
				return errors.New("give --image or --push, not both")
			}
			t, err := a.pluginTarget(ctx)
			if err != nil {
				return err
			}
			req := api.PluginUpgradeRequest{Image: image, Grants: grants}
			if push != "" {
				if req.Image, err = a.pushPluginImage(ctx, t, name, push); err != nil {
					return err
				}
			}
			fmt.Fprintf(a.err, "→ upgrade %s\n", name)
			var m pluginsdk.Manifest
			if err := t.client.Do(ctx, "POST", "/v1/plugins/"+url.PathEscape(name)+"/upgrade", req, &m); err != nil {
				var se *api.StatusError
				if errors.As(err, &se) && se.Status == 409 {
					fmt.Fprintln(a.out, se.Message)
					return nil
				}
				return err
			}
			if a.json() {
				return a.printJSON(m)
			}
			fmt.Fprintf(a.out, "%s %s upgraded (%s)\n", m.Name, m.Version, strings.Join(m.Capabilities, ", "))
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&image, "image", "", "image the server pulls")
	f.StringVar(&push, "push", "", "local image to push to the server's registry")
	f.StringSliceVar(&grants, "grant", nil, "capabilities to add, comma-separated")
	return cmd
}

func (a *app) pluginInstallCmd() *cobra.Command {
	var image, push, memory, reserve string
	var grants, env []string
	cmd := &cobra.Command{
		Use:   "install <name> [--image <ref> | --push <local image>]",
		Short: "Install a plugin, or upgrade an installed one",
		Long: `Install a plugin, or upgrade an installed one.

Without --image or --push, name is one of clowdr's official plugins (analytics, indexnow, npm,
telegram; docs/plugin-host.md): the server installs the one released with its own version, with
what it asks for granted, and upgrades it with clowdrd.

--image takes any reference the server can pull (pin a digest: ghcr.io/acme/ota@sha256:…).
--push sends a local image to the server's own registry first: a private plugin never leaves
your machine and the server.

The plugin starts, answers its manifest, and is refused if it asks for a capability that was
not granted (` + strings.Join(pluginsdk.Capabilities, ", ") + `).`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			name := args[0]
			if image != "" && push != "" {
				return errors.New("give --image or --push, not both")
			}
			var mem, res int64 // 0: what the plugin's manifest asks for
			var err error
			if memory != "" {
				if mem, err = config.ParseBytes(memory); err != nil || mem <= 0 {
					return fmt.Errorf("bad --memory %q", memory)
				}
			}
			if reserve != "" {
				if res, err = config.ParseBytes(reserve); err != nil || res <= 0 {
					return fmt.Errorf("bad --reserve %q", reserve)
				}
			}
			req := api.PluginRequest{Name: name, Image: image, Grants: grants, Memory: mem, Reserve: res, Env: map[string]string{}}
			for _, kv := range env {
				k, v, ok := strings.Cut(kv, "=")
				if !ok || k == "" {
					return fmt.Errorf("bad --env %q: want KEY=value", kv)
				}
				req.Env[k] = v
			}
			t, err := a.pluginTarget(ctx)
			if err != nil {
				return err
			}
			if push != "" {
				if req.Image, err = a.pushPluginImage(ctx, t, name, push); err != nil {
					return err
				}
			}
			if req.Image == "" {
				fmt.Fprintf(a.err, "→ install the official plugin %s\n", name)
			} else {
				fmt.Fprintf(a.err, "→ install %s from %s\n", name, req.Image)
			}
			var m pluginsdk.Manifest
			if err := t.client.Do(ctx, "POST", "/v1/plugins", req, &m); err != nil {
				return err
			}
			if a.json() {
				return a.printJSON(m)
			}
			fmt.Fprintf(a.out, "%s %s installed (%s)\n", m.Name, m.Version, strings.Join(m.Capabilities, ", "))
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&image, "image", "", "image the server pulls")
	f.StringVar(&push, "push", "", "local image to push to the server's registry")
	f.StringSliceVar(&grants, "grant", nil, "capabilities the plugin may use, comma-separated")
	f.StringVar(&memory, "memory", "", "memory limit of the plugin's container (default: what its manifest asks for)")
	f.StringVar(&reserve, "reserve", "", "memory it counts against the server when a deploy checks for room (default: its manifest's, or --memory)")
	f.StringArrayVar(&env, "env", nil, "KEY=value for the plugin's environment (repeatable)")
	return cmd
}

// pushPluginImage pushes a local image as plugin/<name>:i-<id> and returns the reference the
// server knows it by.
func (a *app) pushPluginImage(ctx context.Context, t *target, name, local string) (string, error) {
	out, err := exec.CommandContext(ctx, "docker", "image", "inspect", "-f", "{{.Id}}", local).Output()
	if err != nil {
		return "", fmt.Errorf("image %s is not built locally", local)
	}
	id := strings.TrimPrefix(strings.TrimSpace(string(out)), "sha256:")
	if len(id) < 12 {
		return "", fmt.Errorf("image %s has no id", local)
	}
	tag := "i-" + id[:12]
	repo := spec.PluginImages + "/" + name + ":" + tag
	ref := t.client.Host() + "/" + repo
	if err := run(ctx, nil, "docker", "tag", local, ref); err != nil {
		return "", err
	}
	defer exec.Command("docker", "image", "rm", ref).Run()
	fmt.Fprintf(a.err, "→ push %s\n", ref)
	if err := pushImage(ctx, ref, t.client.Host(), spec.PluginImages, t.client.Token); err != nil {
		return "", fmt.Errorf("push %s: %w", local, err)
	}
	return registry.ImagePrefix + repo, nil
}

func (a *app) pluginLsCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "ls",
		Short: "List plugins",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			t, err := a.pluginTarget(cmd.Context())
			if err != nil {
				return err
			}
			var ls []plugin.Status
			if err := t.client.Do(cmd.Context(), "GET", "/v1/plugins", nil, &ls); err != nil {
				return err
			}
			if a.json() {
				return a.printJSON(ls)
			}
			a.printPlugins(ls)
			return nil
		},
	}
}

func (a *app) printPlugins(ls []plugin.Status) {
	w := a.table("PLUGIN", "VERSION", "STATE", "MEMORY", "CAPABILITIES", "IMAGE")
	for _, p := range ls {
		state := p.State
		if p.Restarts > 0 {
			state += fmt.Sprintf(" (%d restarts)", p.Restarts)
		}
		mem := "-"
		if p.Memory > 0 {
			mem = config.FormatBytes(p.Memory)
		}
		if p.Reserve > 0 && p.Reserve < p.Memory {
			mem = config.FormatBytes(p.Reserve) + "/" + mem // counted / limit
		}
		caps := strings.Join(p.Capabilities, ",")
		if caps == "" {
			caps = "-"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", p.Name, p.Version, state, mem, caps, p.Image)
	}
	w.Flush()
}

func (a *app) pluginRmCmd() *cobra.Command {
	var purge bool
	cmd := &cobra.Command{
		Use:   "rm <name>",
		Short: "Remove a plugin (its data stays unless --purge)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			t, err := a.pluginTarget(cmd.Context())
			if err != nil {
				return err
			}
			path := "/v1/plugins/" + url.PathEscape(args[0])
			if purge {
				if !confirm("remove plugin " + args[0] + " and delete its data?") {
					return errors.New("cancelled")
				}
				path += "?purge=1"
			}
			if err := t.client.Do(cmd.Context(), "DELETE", path, nil, nil); err != nil {
				return err
			}
			if purge {
				fmt.Fprintf(a.out, "%s removed with its data\n", args[0])
			} else {
				fmt.Fprintf(a.out, "%s removed; its data stays (clowctl plugin rm --purge %s deletes it)\n", args[0], args[0])
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&purge, "purge", false, "delete the plugin's data volume too")
	return cmd
}

func (a *app) pluginRestartCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "restart <name>",
		Short: "Start a plugin's container again",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			t, err := a.pluginTarget(cmd.Context())
			if err != nil {
				return err
			}
			if err := t.client.Do(cmd.Context(), "POST", "/v1/plugins/"+url.PathEscape(args[0])+"/restart", nil, nil); err != nil {
				return err
			}
			fmt.Fprintf(a.out, "%s restarted\n", args[0])
			return nil
		},
	}
}

func (a *app) pluginLogsCmd() *cobra.Command {
	var follow bool
	var tail string
	cmd := &cobra.Command{
		Use:   "logs <name>",
		Short: "Output of a plugin's container",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			t, err := a.pluginTarget(cmd.Context())
			if err != nil {
				return err
			}
			path := "/v1/plugins/" + url.PathEscape(args[0]) + "/logs?tail=" + url.QueryEscape(tail)
			if follow {
				path += "&follow=1"
			}
			rc, err := t.client.Raw(cmd.Context(), "GET", path)
			if err != nil {
				return err
			}
			defer rc.Close()
			_, err = io.Copy(plainWriter{a.out}, rc)
			return err
		},
	}
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "keep streaming")
	cmd.Flags().StringVar(&tail, "tail", "100", "lines from the end, or all")
	return cmd
}
