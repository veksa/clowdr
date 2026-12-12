# Server plugins

A server plugin adds a feature to clowdrd without being part of it: an image the admin
installs, run by clowdrd as a container, that serves HTTP on a unix socket. clowdrd passes it the
requests of its routes and the events it asked for, and it calls clowdrd back through the host
API. Everything a plugin does goes through these hooks, the same for every plugin: clowdrd knows
no plugin by name, so anyone can write one (a report to email, alerts to WhatsApp, their own
analytics). A server that installs no plugin pays nothing for them. Not to be confused with [Claude Code plugins](plugins.md), which the npm
registry serves.

It needs clowdrd 0.10.0 or newer (`plugin-host` in `clowctl version`'s features).

## Install

clowdr's own plugins are installed by name. clowdrd carries none of their code: each is a binary
of its own in clowdr's release, next to clowdrd (`clowdr-plugin-<name>_linux_<arch>`, 7–9 MB).
The server downloads the one of its version, checks it against the release's signed
`checksums.txt` like `clowctl self-update`, and builds the plugin's image itself
(`clowdr.local/plugin-<name>:v<version>`: the binary alone, run as nobody; no registry). It grants
what the plugin's manifest asks for, and does it all again whenever clowdrd is upgraded, removing
the old image; a rollback builds the older one again. The server needs to reach github.com when a
plugin is installed or upgraded; if it cannot, the plugin keeps running its old version and
`clowctl platform status` says so. A clowdrd built from a working tree takes the binaries from
`/usr/local/lib/clowdr/plugins` instead:

| Official plugin | What it does |
|---|---|
| [`telegram`](plugins/telegram.md) | delivers notifications (the server's alerts among them) to a Telegram chat |
| [`indexnow`](plugins/indexnow.md) | submits a site's pages to IndexNow after each deploy, and serves its key file |
| [`analytics`](analytics.md) | product analytics: follows the projects' analytics streams, keeps an index, rollups, an S3 archive, a daily digest and install notifications |
| [`npm`](npm.md) | the private npm registry at `/npm/` and the [Claude Code plugin marketplace](plugins.md) at `/plugins/`; the `npm:` section of `platform.yml` installs it |

```sh
clowctl plugin install telegram --env TELEGRAM_TOKEN=<bot token> --env TELEGRAM_CHAT_ID=<chat>
```

Plugins can also be declared in `platform.yml`; clowdrd installs them at start, and again when
their image, env or config changes there. `config` reaches the plugin as JSON in
`$CLOWDR_CONFIG`. `clowctl platform status` warns about one that did not install:

```yaml
install:
  telegram: { env: { TELEGRAM_TOKEN: "…", TELEGRAM_CHAT_ID: "…" } }
  npm: { config: { npm: { publish: true } } }
  ota: { image: ghcr.io/acme/ota@sha256:…, grants: [http:public, http:project], memory: 32m }
```

Any other plugin comes from an image:

```sh
# a public plugin: any image the server can pull; pin a digest
clowctl plugin install ota --image ghcr.io/acme/ota@sha256:… \
  --grant http:public,http:project,events:projects --memory 24m

# a private plugin: a local image goes to the server's own registry, nowhere else
docker build -t ota-plugin plugins/ota
clowctl plugin install ota --push ota-plugin --grant http:public,http:project,events:projects

clowctl plugin ls                 # version, state (running, sleeping, down, dev), reserve/limit, capabilities
clowctl plugin upgrade ota --image ghcr.io/acme/ota@sha256:…   # keeps grants, env and memory
clowctl plugin upgrade ota --push ota-plugin --grant net:egress  # --grant adds what the new version asks for
clowctl plugin logs ota -f
clowctl plugin history [ota]      # installs, upgrades, removals, restarts: by which admin token or clowdrd, failures
clowctl plugin restart ota
clowctl plugin rm ota             # the data volume stays; --purge deletes it
```

`upgrade` without `--image` or `--push` pulls the reference the plugin was installed from again (a
moving tag); a digest needs the new one named, a pushed plugin `--push`. An official plugin
follows clowdrd by itself: `upgrade` only tries its move to this clowdrd's version again, when
that failed. Installing again also upgrades, with whatever grants, env and memory it is given. The new container starts and must answer its manifest within 30 s with
the name it was installed under and no capability beyond the grants; otherwise it is removed, the
previous version starts again, and nothing is saved. The upgrade itself has a gap of a few seconds:
the old container stops before the new one starts, since both serve on the same socket.

A private image is pushed as `plugin/<name>:i-<image id>` and runs as
`clowdr.local/plugin/<name>:…`; no project may be called `plugin`. GC keeps the image of every
installed plugin and removes the others an hour after their push.

Every command is for the admin token.

## Capabilities

| Capability | What the plugin gets |
|---|---|
| `http:public` | `https://deploy.<domain>/x/<plugin>/…`, any method, no token |
| `http:project` | `/v1/projects/<project>/x/<plugin>/…` with a token of that project or an admin token |
| `http:admin` | `/v1/x/<plugin>/…` with an admin token |
| `http:mounts` | with `http:public`: the top-level paths of the deploy host its manifest names (`"mounts": ["/npm/"]`), passed with their path as is, no token checked; two plugins cannot mount one path, and clowdrd's own paths (`/v1/`, `/v2/`, `/x/`, `/sdk/`, `/.well-known/`, …) cannot be mounted |
| `events:projects` | the list of projects, and their renames and removals |
| `notify:deliver` | the notifications to deliver: the server's alerts (crash, OOM, restart loop, failing health check, 5xx, disk, memory, nginx, deploys, recoveries; the same one at most every ten minutes) and what plugins send |
| `notify:send` | sending notifications through the host API, to whatever plugins deliver them |
| `hooks:deploy` | the deploy hooks of services with a `plugins.<plugin>` block in `deploy.yml`: check it, claim paths of the service's domains, and run once a release is live |
| `hooks:cli` | `clowctl <plugin> …` runs in the plugin, with the project's token |
| `sites:read` | reading the server's own sites through its nginx (host API `fetch`), with no network |
| `logs:read` | listing, reading and following the projects' streams (app, trace, metric, analytics, access) through the host API; never the server's own |
| `logs:write` | appending to the projects' analytics streams (records brought in from elsewhere); no other kind |
| `net:egress` | a network with a way out; without it the container has only its loopback |

## The container

| | |
|---|---|
| name, volume | `clowdr-plugin-<name>` |
| socket | `/run/clowdr/plugin.sock` (`$CLOWDR_SOCKET`); the plugin creates it |
| data | `/data` (`$CLOWDR_DATA`), a volume that survives upgrades. Docker gives a new volume the owner of the image's `/data`: an image that runs as another user than root has `/data` owned by that user (`COPY --chown=65534:65534 data /data`) |
| root file system | read-only; `/tmp` is a 16 MB tmpfs |
| limits | `--memory`, `limits.pids` and `limits.cpus` of `platform.yml`; no `NET_RAW`, `no-new-privileges` |
| network | none, or Docker's bridge with `net:egress` |
| host API | `/run/clowdr/host.sock` (`$CLOWDR_HOST`), served by clowdrd |
| environment | `CLOWDR_PLUGIN`, `CLOWDR_SOCKET`, `CLOWDR_HOST`, `CLOWDR_DATA`, `CLOWDR_DOMAIN` (the server's `domain`), `CLOWDR_CONFIG` (the `config` of `platform.yml`'s `install:`, JSON), and every `--env` |
| restart | `unless-stopped`; clowdrd starts installed plugins when it starts, after nginx |

A plugin has two amounts of memory: its limit (`memory`), which caps its peaks, and its reserve
(`reserve`), what it takes as a rule. The reserve counts against the server like a service's
memory: a deploy that would not fit beside the plugins is refused. It is also the container's soft
limit: under memory pressure the kernel reclaims from a plugin above its reserve first. Without a
reserve the whole limit counts. The official plugins idle at about 6 MB and reserve 8–32 MB
(`clowctl plugin ls` shows `reserve/limit`); `--reserve` and `reserve:` under `install:` set
another.

A plugin whose manifest says `"on_demand": true` does nothing between calls, so it does not run
between them: clowdrd stops its container after 10 minutes without a call and starts it on the
next one — a route, a hook, a command, an event, a notification — which waits the fraction of a
second it takes to start. A stopped plugin counts nothing against the server; `clowctl plugin
ls` shows it as `sleeping`. npm, telegram and indexnow are on demand; analytics, which follows
the streams, is not. In Go: `pluginsdk.Plugin{OnDemand: true}`.

On the host, the socket folder is `/run/clowdr-plugins/<name>`.

## Protocol (API 1)

The plugin is an HTTP/1.1 server on its socket.

`GET /_clowdr/manifest`:

```json
{ "name": "ota", "version": "1.4.0", "api": 1, "description": "…",
  "capabilities": ["http:public", "http:project", "events:projects"], "memory": 33554432, "reserve": 8388608,
  "on_demand": true }
```

The same JSON in the image's label `io.clowdr.plugin.manifest` lets clowdrd know what a plugin asks
for before running it: an install without `--memory` takes its `memory` and `reserve`, and an official plugin
is granted its `capabilities`. A Go plugin prints it when run with the argument `manifest`
(`docker build --label "io.clowdr.plugin.manifest=$(go run . manifest)"`).

`POST /_clowdr/events` (with `events:projects`), answered with any 2xx; an event that fails is
tried three times and then dropped:

```json
{ "kind": "projects", "projects": ["blog", "shop"] }
{ "kind": "project.renamed", "project": "shop", "to": "store" }
{ "kind": "project.removed", "project": "store" }
```

`projects` comes when the plugin starts and every hour after: a plugin that missed a removal drops
the data of every project the list no longer has.

### Status

A plugin whose manifest says `"status": true` answers `GET /_clowdr/status` with what is wrong with
it, for `clowctl platform status`: a setting it lacks, a delivery that failed, an archive it
could not write. It answers at once, from what it knows already:

```json
{ "problems": [ { "project": "shop", "text": "no mail server set: clowctl reports config" },
                { "text": "the last report did not go out at 2026-05-01T07:00:00Z: timeout" } ] }
```

`clowctl platform status` prints each as `! plugin <name>[, project <project>]: <text>` (at most 50
per plugin). A plugin is asked when the status is, with 3 seconds to answer; one that does not
answer is a problem itself. A sleeping on-demand plugin is not woken: clowdrd asks it before it
goes to sleep and shows that answer while it sleeps. In Go: `Status func(ctx) []pluginsdk.Problem`.
The telegram plugin says when a notification last failed to reach the chat (until one gets
through), the analytics plugin which projects' archives fail.

### Notifications

clowdrd has one notification bus. Into it go the server's alerts and what plugins with
`notify:send` post to the host API; out of it every notification goes to each plugin with
`notify:deliver`, as an event (at most 32 on their way at once; more are dropped and logged):

```json
{ "kind": "notify", "notify": { "time": "2026-12-11T10:00:00Z", "project": "shop", "service": "api",
  "source": "clowdrd", "kind": "crash", "severity": "error", "title": "", "text": "exited with code 1",
  "detail": "<last log lines>" } }
```

`source` is `clowdrd` for an alert of the server, else the plugin that sent it; `project` is
`_platform` for the server itself (disk, memory, nginx). A plugin that sends does not know which
ones deliver: a report plugin writes once, and Telegram, email or WhatsApp plugins each deliver
it. `clowctl platform status` says which plugins deliver, and warns when none does.

### Host API

clowdrd serves an HTTP API to each plugin on `$CLOWDR_HOST`, a socket of that plugin alone: a call
on it is the plugin's, and what it may call follows its grants (403 otherwise).

| Call | Capability | |
|---|---|---|
| `POST /v1/notify` | `notify:send` | a notification as above, without `source`, which clowdrd sets; `text` or `title` is required, `severity` is `info` by default; 202, at most 60 a minute (429) |
| `GET /v1/logs/streams?project=&kind=` | `logs:read` | the streams, with the hour of their oldest line and their size on disk |
| `GET /v1/logs/read?project=&kind=&name=&since=&until=&contains=` | `logs:read` | the lines of one stream (`name` is the service, `_` for the access log), NDJSON `{"t": <unix ns>, "l": "…"}`, oldest first; `since` and `until` in unix nanoseconds |
| `GET /v1/logs/follow?kind=` | `logs:read` | every new line of that kind, of every project, as NDJSON `{"project", "name", "line"}` while the call is open; a follower that falls 4096 lines behind gets `{"project", "missed": <time>}` instead, and reads that project back from then |
| `POST /v1/logs/append?project=&kind=analytics&name=` | `logs:write` | NDJSON lines into a project's analytics stream; 204 |
| `POST /v1/fetch` | `sites:read` | `{"url": "https://<domain>/<path>"}` for a domain a service of the server is deployed on: what its nginx answers to a GET (status, headers, body up to 64 MB, `X-Clowdr-Fetched: 1`), over loopback; redirects are not followed, the server's own certificate is not checked |

In Go: `(&pluginsdk.Host{}).Notify(ctx, pluginsdk.Notification{…})`, `….Fetch(ctx, url)`,
`….LogStreams`, `….ReadLog`, `….FollowLog`, `….AppendLog`. `GET /v1/version` lists the plugins
that run in `plugins`, to any token, so a CLI can tell whether a plugin serves its routes.

### Deploy hooks

A service names the plugins that hook into its deploys with a block each, which clowdrd passes on
without reading it; `envs` limits a block to some envs (default: all):

```yaml
services:
  web:
    port: 8080
    domains: { prod: [example.com] }
    plugins:
      indexnow: { key: 3f6c1a9e0b7d4c2a, envs: [prod] }
      audit: { level: 2 }        # anyone's plugin, the same way
```

For each block, clowdrd calls the plugin with `hooks:deploy`, with the service as deployed
(`{"project", "name", "domains", "config"}`, `config` being the block as JSON):

| Hook | When | Answer |
|---|---|---|
| `POST /_clowdr/hooks/prepare` | before a deploy or an apply, within 30 s | `{"routes": [{"path": "/<key>.txt", "exact": true}, {"path": "/_audit/"}]}`, paths of the service's domains for the plugin's public routes; any other status than 2xx refuses the deploy with the plugin's text |
| `POST /_clowdr/hooks/live` | once a release is live after a deploy or a rollback (with `id`, `version`, `rollback`), within 2 min | text, streamed: each line shows in `clowctl deploy`'s output as `<plugin>: <line>`; nothing it does fails the release |

A block for a plugin that does not run with `hooks:deploy` refuses the deploy. The routes go with
the release, so a rollback takes back the routes of the release it returns to; an exact route
reaches the plugin with its own path (`/<key>.txt`), a folder as below. `--no-hooks` on
`deploy` and `rollback` skips the live hooks.

### Commands

`clowctl <plugin> <args…>`, for a name that is neither clowctl's command nor a `clowctl-<name>`
on `PATH` (below), runs in the plugin with `hooks:cli`: clowctl posts to
`/v1/projects/<project>/plugins/<plugin>/cli` with the project's token, and clowdrd to the
plugin's `POST /_clowdr/hooks/cli`:

```json
{ "args": ["web", "/posts/new"], "project": "shop", "env": "prod", "admin": false,
  "services": [{ "project": "shop", "name": "web", "domains": ["example.com"], "config": {…} }] }
```

`services` are the project's services with a block for the plugin, as deployed now. The answer
is NDJSON, `{"out": "…"}` and `{"err": "…"}` as they come and `{"exit": 0}` at the end; clowctl
prints them and exits with the code.

Requests of its routes arrive under a prefix of their kind, so a public request never reaches a
handler of another kind:

| Outside | The plugin sees |
|---|---|
| `/x/ota/manifest?x=1` | `/public/manifest?x=1` |
| `/v1/projects/shop/x/ota/updates` | `/projects/shop/updates` |
| `/v1/x/ota/stats` | `/admin/stats` |
| `/npm/@acme/tool` (a mount of `http:mounts`) | `/npm/@acme/tool`, a public request |

and these headers, which clowdrd sets after dropping any `X-Clowdr-*` the client sent:

| Header | |
|---|---|
| `X-Clowdr-Route` | `public`, `project` or `admin` |
| `X-Clowdr-Project` | the project of a project route, or of the domain a public request came to (below) |
| `X-Clowdr-Env` | the env of the project token; empty for an admin token |
| `X-Clowdr-Admin` | `1` when an admin token made the request |
| `X-Clowdr-Principal` | who made a project or admin request: `admin:<token id>` or `<project>/<env>:<token id>`, for the plugin's own audit log |
| `X-Forwarded-For`, `X-Forwarded-Host`, `X-Forwarded-Proto` | the client, the host it asked for, `https` |
| `X-Forwarded-Prefix` | the path in front of the plugin's own: `/x/ota`; with `X-Forwarded-Host` it builds the absolute URLs the plugin hands out |

A project or admin request reaches the plugin without its `Authorization` and `Cookie` headers:
clowdrd checked the token, the plugin never sees it. A public request keeps them. Responses
stream through unbuffered; a plugin that does not answer makes it a 502, one that is down a 503.

### On a project's domains

A plugin's public routes can also live on a project's own domains, where its clients already
go, with a route of a service in `deploy.yml`:

```yaml
services:
  api:
    domains: { prod: [api.example.com] }
    routes:
      - { path: /_ota/, plugin: ota, timeout: 60s, max_body: 1m }
```

`https://api.example.com/_ota/manifest` reaches the plugin as `/public/manifest` with
`X-Clowdr-Project: shop` and `X-Forwarded-Prefix: /_ota`: the project is the one whose domain
the client asked, which no header of the client can change (nginx passes the route to clowdrd
under `/_plugin/<project>/<plugin>/`, a path nothing else reaches). The path is a folder other
than `/`; `timeout`, `buffering` and `max_body` work as on any route, `nginx_extra` does not.
A deploy of such a route to a clowdrd without the plugin host is refused.

## Write one in Go

`github.com/veksa/clowdr/pluginsdk` holds the protocol and a server for it, on the standard
library only:

```go
package main

import (
	"context"
	"io"
	"log"
	"net/http"
	"os/signal"
	"syscall"

	"github.com/veksa/clowdr/pluginsdk"
)

func main() {
	public := http.NewServeMux()
	public.HandleFunc("GET /hello", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "hello from "+pluginsdk.BaseURL(r)+" for "+pluginsdk.Project(r)+"\n")
	})
	p := &pluginsdk.Plugin{Name: "hello", Version: "1.0.0", Public: public,
		Events: func(ctx context.Context, e pluginsdk.Event) error { return nil }}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	log.Fatal(p.ListenAndServe(ctx))
}
```

The capabilities follow from the handlers that are set: `Events`, `Deliver`, `Prepare` and
`Live`, `CLI`; `Sends`, `ReadsSites` and `Egress` ask for the rest. Each
handler sees only its own path (`/x/hello/hello` arrives as `/hello`); `Project`, `Env`,
`Admin`, `BaseURL` and `ClientIP` read what clowdrd set; `DataDir` is the volume. A plugin in
another language implements the [protocol](#protocol-api-1) itself.

## Commands on the developer's machine

A plugin whose commands run in itself needs nothing on the developer's machine ([Commands](#commands)).
One whose client side does local work (a build, an upload) ships a program named `clowctl-<name>` on `PATH` (an npm package's `bin`
counts under `yarn`/`npx`). `clowctl ota publish --channel prod` runs `clowctl-ota publish
--channel prod` when clowctl has no command `ota`, the way git runs `git-<name>`. clowctl
resolves the target as for its own commands (the global flags before the name, `deploy.yml`, the
contexts) and passes it in the environment:

| Variable | |
|---|---|
| `CLOWDR_SERVER` | `https://deploy.example.com` |
| `CLOWDR_TOKEN` | the token clowctl would send (absent when it has none) |
| `CLOWDR_FINGERPRINT` | the pinned certificate of a server without a domain |
| `CLOWDR_PROJECT`, `CLOWDR_ENV` | the project and env |

The command calls the plugin's project routes, `$CLOWDR_SERVER/v1/projects/$CLOWDR_PROJECT/x/ota/…`,
with `Authorization: Bearer $CLOWDR_TOKEN`; its exit code is clowctl's.

## Develop a plugin

Run the plugin on your machine and point a local clowdrd (`test/stand/stand.sh`) at its socket:

```sh
clowdrd --plugin-dev ota=/tmp/ota.sock …
```

A developer plugin has every capability, no container and no record; `clowctl plugin ls` shows
it as `dev`, and `install` refuses its name until clowdrd restarts without the flag.

## Cost

clowdrd itself: one record per plugin, one hourly event and a listening socket per plugin for
the host API; nothing for a server without plugins.
Each plugin is its own process: a Go plugin idles at 6–10 MB, and what counts against the server
is its reserve.
