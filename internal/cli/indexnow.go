package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/veksa/clowdr/internal/api"
	"github.com/veksa/clowdr/internal/config"
	"github.com/veksa/clowdr/internal/spec"
	"github.com/veksa/clowdr/internal/store"
)

// notifyIndexNow submits the service's sitemap to IndexNow after a deploy or a rollback, when
// deploy.yml has an indexnow block for this env and --no-indexnow is not set. It only warns: the
// release is live whatever IndexNow answers.
func (a *app) notifyIndexNow(ctx context.Context, d *config.Deploy, name string) {
	if a.noIndexNow || d == nil {
		return
	}
	if n := d.IndexNowSpec(name, a.env); n != nil {
		a.indexNow.Notify(ctx, *n, nil).Write(a.err, name)
	}
}

// warnRolledBackKey says when a rollback went back to a release deployed without the service's
// IndexNow key: the server serves the key file of the release's own spec, so the file is gone
// until the next deploy, and IndexNow will refuse the submission unless the site serves it.
func (a *app) warnRolledBackKey(ctx context.Context, c *api.Client, name string, rel *store.Release) {
	n := a.deploy.IndexNowSpec(name, a.env)
	if a.noIndexNow || n == nil || rel == nil || rel.Spec.IndexNowKey == n.Key {
		return
	}
	if serves, err := a.servesIndexNowKeyFiles(ctx, c, n.Key); err == nil && serves {
		fmt.Fprintf(a.err, "! %s: IndexNow key file gone: the release rolled back to was deployed without this key, so the server does not serve /%s.txt until the next deploy\n", name, n.Key)
	}
}

func (a *app) indexNowCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "indexnow [service] [path...]",
		Short: "Tell IndexNow about a service's pages: every URL of its sitemap, or the paths given",
		Long: `Submits a service's pages to IndexNow (Bing, Yandex, Seznam, Naver; not Google), as a deploy
does on its own: every URL of the sitemap from the service's indexnow block in deploy.yml, or only
the paths given (clowctl indexnow web /posts/new-post). Without a service, the only service with
an indexnow block is used. The key file https://<host>/<key>.txt has to answer with the key
first. Exits with 1 when the submission did not go through.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			d, err := a.needDeploy()
			if err != nil {
				return err
			}
			name, paths := "", args
			if len(args) > 0 && !strings.HasPrefix(args[0], "/") {
				name, paths = args[0], args[1:]
			}
			if name == "" {
				if name, err = onlyIndexNowService(d); err != nil {
					return err
				}
			}
			if _, ok := d.Services[name]; !ok {
				return fmt.Errorf("service %q is not in deploy.yml", name)
			}
			for _, p := range paths {
				if !spec.ValidPath(p) {
					return fmt.Errorf("%q is not a URL path starting with /", p)
				}
			}
			n := d.IndexNowSpec(name, a.env)
			if n == nil {
				return fmt.Errorf("service %s has no indexnow block for env %s in deploy.yml", name, a.env)
			}
			r := a.indexNow.Notify(cmd.Context(), *n, paths)
			r.Write(a.err, name)
			if !r.OK() {
				return exitError(1)
			}
			return nil
		},
	}
}

func onlyIndexNowService(d *config.Deploy) (string, error) {
	var with []string
	for _, n := range d.ServiceNames() {
		if d.Services[n].IndexNow != nil {
			with = append(with, n)
		}
	}
	switch len(with) {
	case 0:
		return "", errors.New("no service in deploy.yml has an indexnow block")
	case 1:
		return with[0], nil
	}
	return "", fmt.Errorf("several services have an indexnow block (%s): name one", strings.Join(with, ", "))
}
