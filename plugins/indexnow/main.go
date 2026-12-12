// The indexnow plugin tells IndexNow which pages of a site changed, after each deploy and
// rollback of a service with a plugins.indexnow block in deploy.yml, and serves its key file on
// the service's domains (docs/plugins/indexnow.md). It reads the sitemap through the server's
// nginx (sites:read) and posts to IndexNow (net:egress).
//
//	clowctl plugin install indexnow
//	clowctl indexnow [service] [path…]
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/veksa/clowdr/pluginsdk"
	// the image is the binary alone: the roots to check api.indexnow.org come with it
	_ "golang.org/x/crypto/x509roots/fallback"
)

var version = "dev"

// DefaultSitemap is the sitemap path of a block that does not name one.
const DefaultSitemap = "/sitemap.xml"

// config is a plugins.indexnow block.
type config struct {
	// Key is public by design: anyone can read it at https://<host>/<key>.txt.
	Key string `json:"key"`
	// Sitemap is DefaultSitemap unless given.
	Sitemap string `json:"sitemap"`
	// Host is the first domain of the service without a wildcard unless given.
	Host string `json:"host"`
}

var keyRe = regexp.MustCompile(`^[A-Za-z0-9-]{8,128}$`)

// resolve resolves a service's block: where to submit. ok is false when the service has no domain
// in this env, so there is nothing to submit.
func resolve(s pluginsdk.Service) (Site, bool, error) {
	var c config
	if len(s.Config) > 0 {
		if err := json.Unmarshal(s.Config, &c); err != nil {
			return Site{}, false, err
		}
	}
	if c.Key == "" {
		return Site{}, false, fmt.Errorf("key is required, for example %s (it is public, any random string will do)", newKey())
	}
	if !keyRe.MatchString(c.Key) {
		return Site{}, false, errors.New("key must be 8 to 128 letters, digits or '-'")
	}
	if c.Sitemap == "" {
		c.Sitemap = DefaultSitemap
	}
	if !strings.HasPrefix(c.Sitemap, "/") || strings.ContainsAny(c.Sitemap, " \t\r\n#") {
		return Site{}, false, errors.New("sitemap must be a path starting with /")
	}
	if len(s.Domains) == 0 {
		return Site{}, false, nil
	}
	if c.Host == "" {
		for _, d := range s.Domains {
			if !strings.HasPrefix(d, "*.") {
				c.Host = d
				break
			}
		}
		if c.Host == "" {
			return Site{}, false, errors.New("no domain without a wildcard to submit: give host")
		}
	} else if !slices.Contains(s.Domains, c.Host) {
		return Site{}, false, fmt.Errorf("host %s is not one of the service's domains", c.Host)
	}
	return Site{Host: c.Host, Key: c.Key, Sitemap: c.Sitemap}, true, nil
}

// keys are the key files the plugin serves, by project: every key a deploy of the project
// named, so a rollback to an older release finds its key too.
type keys struct {
	mu   sync.Mutex
	path string
	m    map[string][]string
}

// loadKeys reads the keys the plugin served; a file it cannot read is logged and started over
// (each deploy writes its key again).
func loadKeys(path string) *keys {
	k := &keys{path: path, m: map[string][]string{}}
	b, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(b, &k.m)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Printf("indexnow: %s: %v; the keys start over, each deploy writes its own again", path, err)
		k.m = map[string][]string{}
	}
	return k
}

func (k *keys) add(project, key string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if slices.Contains(k.m[project], key) {
		return nil
	}
	k.m[project] = append(k.m[project], key)
	return k.save()
}

func (k *keys) has(project, key string) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.Contains(k.m[project], key)
}

// event keeps the keys of the projects there are.
func (k *keys) event(_ context.Context, e pluginsdk.Event) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	switch e.Kind {
	case pluginsdk.EventProjects:
		for p := range k.m {
			if !slices.Contains(e.Projects, p) {
				delete(k.m, p)
			}
		}
	case pluginsdk.EventProjectRenamed:
		if v, ok := k.m[e.Project]; ok {
			k.m[e.To] = v
			delete(k.m, e.Project)
		}
	case pluginsdk.EventProjectRemoved:
		delete(k.m, e.Project)
	default:
		return nil
	}
	return k.save()
}

func (k *keys) save() error {
	b, err := json.Marshal(k.m)
	if err != nil {
		return err
	}
	tmp := k.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, k.path)
}

// serveKey answers /<key>.txt on a project's domains with the key, when a deploy of the project
// named it.
func (k *keys) serveKey(w http.ResponseWriter, r *http.Request) {
	key, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/"), ".txt")
	project := pluginsdk.Project(r)
	if !ok || project == "" || !keyRe.MatchString(key) || !k.has(project, key) {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprintln(w, key)
}

// plugin is the indexnow plugin with its state.
type plugin struct {
	keys     *keys
	notifier *Notifier
}

func (p *plugin) prepare(_ context.Context, s pluginsdk.Service) (pluginsdk.Prepared, error) {
	st, ok, err := resolve(s)
	if err != nil || !ok {
		return pluginsdk.Prepared{}, err
	}
	if err := p.keys.add(s.Project, st.Key); err != nil {
		return pluginsdk.Prepared{}, err
	}
	return pluginsdk.Prepared{Routes: []pluginsdk.HookRoute{{Path: "/" + st.Key + ".txt", Exact: true}}}, nil
}

func (p *plugin) live(ctx context.Context, r pluginsdk.Release, out io.Writer) error {
	st, ok, err := resolve(r.Service)
	if err != nil {
		return err
	}
	if !ok {
		fmt.Fprintf(out, "→ %s: no domains here, nothing to submit\n", r.Name)
		return nil
	}
	p.notifier.Notify(ctx, st, nil).Write(out, r.Name)
	return nil
}

// cli is clowctl indexnow [service] [path…].
func (p *plugin) cli(ctx context.Context, c pluginsdk.CLICall, stdout, stderr io.Writer) int {
	name, paths := "", c.Args
	if len(paths) > 0 && (paths[0] == "-h" || paths[0] == "--help" || paths[0] == "help") {
		fmt.Fprint(stdout, usage)
		return 0
	}
	if len(paths) > 0 && !strings.HasPrefix(paths[0], "/") {
		name, paths = paths[0], paths[1:]
	}
	var svc *pluginsdk.Service
	var with []string
	for i, s := range c.Services {
		with = append(with, s.Name)
		if s.Name == name {
			svc = &c.Services[i]
		}
	}
	switch {
	case name == "" && len(c.Services) == 1:
		svc = &c.Services[0]
	case name == "" && len(c.Services) == 0:
		fmt.Fprintf(stderr, "no service of %s is deployed with a plugins.indexnow block\n", c.Project)
		return 2
	case name == "":
		fmt.Fprintf(stderr, "several services have a plugins.indexnow block (%s): name one\n", strings.Join(with, ", "))
		return 2
	case svc == nil:
		fmt.Fprintf(stderr, "service %s of %s is not deployed with a plugins.indexnow block\n", name, c.Project)
		return 2
	}
	for _, path := range paths {
		if u, err := url.Parse(path); err != nil || !strings.HasPrefix(path, "/") || u.Host != "" || strings.ContainsAny(path, " \t\r\n") {
			fmt.Fprintf(stderr, "%q is not a URL path starting with /\n", path)
			return 2
		}
	}
	st, ok, err := resolve(*svc)
	if err != nil {
		fmt.Fprintf(stderr, "%s: plugins.indexnow: %v\n", svc.Name, err)
		return 2
	}
	if !ok {
		fmt.Fprintf(stderr, "%s has no domains\n", svc.Name)
		return 2
	}
	r := p.notifier.Notify(ctx, st, paths)
	r.Write(stderr, svc.Name)
	if !r.OK() {
		return 1
	}
	return 0
}

const usage = `clowctl indexnow [service] [path…]

Submits a service's pages to IndexNow (Bing, Yandex, Seznam, Naver; not Google), as each deploy
does: every URL of its sitemap, or only the paths given (clowctl indexnow web /posts/new-post).
Without a service, the only service with a plugins.indexnow block is used. Exits with 1 when the
submission did not go through.
`

// viaHost sends the requests for the server's sites through the host API, and the others
// (IndexNow itself) out through the network.
type viaHost struct {
	host     *pluginsdk.Host
	endpoint string
}

func (v viaHost) RoundTrip(req *http.Request) (*http.Response, error) {
	if e, err := url.Parse(v.endpoint); err == nil && strings.EqualFold(req.URL.Host, e.Host) {
		return http.DefaultTransport.RoundTrip(req)
	}
	if req.Method != http.MethodGet {
		return nil, fmt.Errorf("%s %s: only GET reaches a site", req.Method, req.URL)
	}
	resp, err := v.host.Fetch(req.Context(), req.URL.String())
	if err != nil {
		return nil, err
	}
	resp.Request = req
	return resp, nil
}

func main() {
	endpoint := os.Getenv("INDEXNOW_ENDPOINT")
	if endpoint == "" {
		endpoint = Endpoint
	}
	p := &plugin{
		keys:     loadKeys(filepath.Join(pluginsdk.DataDir(), "keys.json")),
		notifier: &Notifier{Endpoint: endpoint, HTTP: &http.Client{Transport: viaHost{host: &pluginsdk.Host{}, endpoint: endpoint}}},
	}
	sp := &pluginsdk.Plugin{Name: "indexnow", Version: version, Description: "submits a site's pages to IndexNow after each deploy",
		Public: http.HandlerFunc(p.keys.serveKey), Events: p.keys.event,
		Prepare: p.prepare, Live: p.live, CLI: p.cli, ReadsSites: true, Egress: true, Memory: 32 << 20, Reserve: 8 << 20, OnDemand: true}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if err := sp.ListenAndServe(ctx); err != nil {
		log.Fatal(err)
	}
}

// newKey is a fresh key to suggest when the block has none.
func newKey() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}
