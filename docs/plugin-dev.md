# Writing a server plugin

A server plugin is an HTTP/1.1 server on a unix socket, packed as an image; clowdrd runs it as a
container ([plugin-host.md](plugin-host.md): install, capabilities, the container, cost). This
is for whoever writes one: the protocol, the host API, the Go SDK (`pluginsdk`) and how to try
it without an image. A complete example is `examples/plugin-hello`.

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
tried three times. A rename or a removal the plugin did not take (it was down, or failed) is kept
and posted again, in order, when it is up again (the last 200); a `projects` list is not, the next
one replaces it:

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
`notify:deliver`, as an event (at most 32 on their way at once; more are dropped and logged).
While no deliverer is up yet (clowdrd starting, the one there restarting), up to 32 wait for the
first that comes up; with no deliverer installed at all, a notification is only logged:

```json
{ "kind": "notify", "notify": { "time": "2026-12-11T10:00:00Z", "project": "shop", "service": "api",
  "source": "clowdrd", "kind": "crash", "severity": "error", "title": "", "text": "exited with code 1",
  "detail": "<last log lines>" } }
```

`source` is `clowdrd` for an alert of the server, else the plugin that sent it; `project` is
`_platform` for the server itself (disk, memory, nginx). What a plugin sends is about one of the
projects or none (`_platform` is clowdrd's), with severity `info` (the default), `warn` or `error`;
clowdrd sets `source` and `time`, and cuts the title at 200 bytes and the text and detail at 4000.
At most 60 a minute. A plugin that sends does not know which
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
clowdrd checked the token, the plugin never sees it. A public request keeps them, except an
`Authorization` that carries a clowdr token. `X-Real-IP` and `Forwarded` are dropped: the client is
`X-Forwarded-For`. A route of a kind the plugin was not granted is a 404 before an on-demand
plugin is woken for it. Responses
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
	"net/http"

	"github.com/veksa/clowdr/pluginsdk"
)

func main() {
	public := http.NewServeMux()
	public.HandleFunc("GET /hello", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "hello from "+pluginsdk.BaseURL(r)+" for "+pluginsdk.Project(r)+"\n")
	})
	p := &pluginsdk.Plugin{Name: "hello", Version: "1.0.0", Public: public,
		Events: func(ctx context.Context, e pluginsdk.Event) error { return nil }}
	p.Run(nil)
}
```

`Run` is the plugin's whole `main`: it serves on the socket clowdrd gives it until SIGTERM, or prints
the manifest when run with `manifest`. A plugin with state passes a setup function instead of `nil`,
which reads `pluginsdk.Config`, opens its data and starts its background work with the context it
gets. Setup does not run for `manifest`, so a build needs neither the config nor the data. Once `Run`
returns, the plugin closes what setup opened.

The capabilities follow from what is set:

| Field | Capability |
|---|---|
| `Public`, `Project`, `Admin` (handlers) | `http:public`, `http:project`, `http:admin` |
| `Mounts` (`[]string{"/npm/"}`) | `http:mounts` |
| `Events` | `events:projects` |
| `Deliver` / `Sends` | `notify:deliver` / `notify:send` |
| `Prepare`, `Live` | `hooks:deploy` |
| `CLI` | `hooks:cli` |
| `ReadsSites` | `sites:read` |
| `ReadsLogs`, `WritesLogs` | `logs:read`, `logs:write` |
| `Egress` | `net:egress` |

`Memory` and `Reserve` are what it asks for ([memory](plugin-host.md#the-container)), `OnDemand`
lets it sleep between calls, `Status` says what is wrong with it ([Status](#status)). Each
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
