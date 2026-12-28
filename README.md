# clowdr

Deploy locally built images to a $6 VPS: one binary, a built-in registry, nginx as ingress,
health-gated switching, a token per project. No SSH and no Docker Hub.

- **clowdrd**: the daemon on the server (systemd). API, registry on top of containerd's image store,
  deploys, nginx config generation, Let's Encrypt.
- **clowctl**: the CLI on your machine (Windows, Linux, macOS). Builds locally, pushes only the new
  layers, and deploys.
- **nginx** handles traffic; clowdrd only rewrites its config and reloads it gracefully. If clowdrd
  stops, sites keep working.

## Compared to other self-hosted deploy tools

clowdr is for one small server (1 vCPU, 1 GB) that runs several projects, possibly of different
people. What it costs on the server and what a deploy needs:

| | Idle memory on the server | Deploy setup | Several projects on one host |
|---|---|---|---|
| **clowdr** | clowdrd ~22 MB + nginx ~12 MB (one worker per core, 1 core) | one `deploy.yml` next to the code, `clowctl deploy`; local build, only new layers are pushed; no SSH, no external registry | token, domains, memory quota and network per project |
| Kamal 2 | kamal-proxy ~15 MB | `config/deploy.yml` per app; SSH to the host, an external registry | one config per app; deploy access is SSH access to the host |
| Dokku | small (nginx + shell plugins) | `git push` builds on the server, or `git:from-image` | apps share the host, access by SSH keys |
| Dokploy | 300–400 MB | web UI, builds on the server | yes, through the UI |
| Coolify | 0.5–1.2 GB | web UI, builds on the server | yes, through the UI |
| Nomad | 100 MB+ per agent | job files (HCL), external registry and ingress | namespaces, ACLs |
| k3s | 512 MB minimum, ~1.6 GB with the usual components | Deployment + Service + Ingress manifests, external registry | namespaces, RBAC |

The clowdr numbers are RSS measured with no deploys running (Docker 29.9, nginx:alpine); a
worker of the shared nginx adds ~6 MB per CPU core. The others are their documented minimums or
published idle measurements and depend on the configuration. Kubernetes or Nomad pay off with
several machines; Coolify and Dokploy if you want a UI and build on the server; clowdr builds on
your machine, so the small server never compiles anything.

## Server

Requirements: Linux, Docker 29+ with the containerd image store (the default on new installs:
`curl -fsSL https://get.docker.com | sh`).

```sh
curl -fsSL https://github.com/veksa/clowdr/releases/latest/download/install.sh | sudo sh -s -- --domain example.com
```

- With `--domain`, the API and registry live at `https://deploy.example.com`. Point `deploy` at the
  server with a DNS-only (grey cloud) record; the certificate comes from Let's Encrypt.
- Without a domain, they listen on `https://<ip>:7443` with a self-signed certificate. `install.sh`
  prints its fingerprint, and `clowctl context add --fingerprint` pins it.

On first start clowdrd writes `/etc/clowdr/platform.yml`, starts nginx on :80/:443 and prints
the admin token.
To update the server, run `install.sh` again; it keeps the state. `clowctl self-update` updates
the CLI from the same GitHub Releases. Both accept a release only if its `checksums.txt` carries
an ed25519 signature by the project's release key, which is built into `install.sh` and clowctl
(`install.sh` verifies it with openssl 3). The signature covers the release tag too, so files of
an older release cannot be passed off as a newer one.

The ingress image is `nginx.image` in `platform.yml`. Keep it pinned to a version
(`nginx:1.31.9-alpine`, not `nginx:alpine` or `latest`): clowdrd pulls the image only when it is
missing and recreates nginx only when the name changes, so a moving tag stays on whatever was
pulled first and never gets security fixes. A pinned `x.y.z` tag is rebuilt upstream too (for
fixes in its Alpine base), and clowdrd does not pull it again either: fixes arrive only when the
tag is bumped (or set to a digest, `nginx@sha256:…`). `platform.yml` is written once, so
updating clowdrd does not change the image of an existing server; clowdrd logs a warning at start
when the tag carries no version. To move nginx to a new release, edit `nginx.image` and run
`systemctl restart clowdrd`: it pulls the new image first (a failed pull leaves the old nginx
serving and is logged), then recreates the container, joined to every project network before it
starts. `clowctl platform status` flags an nginx that runs another image than `platform.yml` names,
one that is not in some project's network, and an image with no version.

```sh
clowctl context add prod https://deploy.example.com --token <admin token>
clowctl project create shop --domains example.com,*.example.com --platform redis --memory 600m
clowctl token create --project shop --env prod      # give this to the project / CI
clowctl platform status                             # nginx, certificates, memory and disk, projects, plugins and what they say is wrong
clowctl project rename shop store                   # tokens, releases, images and logs move along
clowctl project rm shop                             # logs, traces, metrics and analytics are deleted too
```

`project rename` starts every service's current release in new containers next to the old ones and
moves traffic when they are healthy, like a deploy. Volumes are copied to their new names, and the
old ones removed after the switch, so the disk needs room for a second copy; a service that mounts a
volume is down during its copy. It refuses a project with addons or a stopped service, and one
declared in `platform.yml`. Afterwards change `project:` in `deploy.yml`,
and `expose_to` / `accept_from` in the `deploy.yml` of other projects: the server rewrote its copy,
but their next deploy would bring the old name back. Anything outside clowdr (a database, a bucket,
secrets) keeps its name.

## Project

`deploy.yml` next to the code:

```yaml
project: shop
envs:
  prod: { server: https://deploy.example.com }

addons: [redis]          # own redis instance, reachable as `redis`

services:
  api:
    path: api
    build: yarn install && yarn build --type ${ENV}
    dockerfile: Dockerfile
    port: 3000
    health: /health
    memory: 300m
    uses: [redis]
    domains:
      prod: [api.example.com]
    routes:
      - { path: /ws, timeout: 24h, buffering: false }
    volumes:
      - uploads:/app/uploads
  web:
    path: web
    port: 8080
    memory: 32m
    domains: { prod: [example.com, www.example.com] }
```

```sh
export CLOWDR_TOKEN=<project token>    # or put it in .clowdr/token.prod (gitignored)
export CLOWDR_SERVER=https://deploy.example.com   # CI: send the token only to this server, whatever deploy.yml says
clowctl deploy api -e prod             # build → push new layers → start → health → switch → drain
clowctl diff -e prod                   # deploy.yml vs the server; clowctl apply applies it
clowctl ps -e prod
clowctl logs api -f -e prod
clowctl rollback api -e prod
clowctl migrate status api -e prod     # with a migrate block: run its image read-only
clowctl indexnow web -e prod           # with the indexnow plugin: submit the sitemap again (or: web /some/page)
```

Images are always built by a local docker engine (Docker Desktop on Windows and macOS, or
colima); the server only receives the new layers. Builds need buildx, which honors `--platform`:
Docker Desktop ships it, with Homebrew's docker it is `brew install docker-buildx`. `clowctl deploy` refuses a docker context or `DOCKER_HOST`
that points at another machine (`ssh://`, a remote `tcp://`). On Windows, `build:` commands run
with the `sh` of Git Bash.

Both sides keep two images per service, the live one and the one before it: the server removes
older ones after each deploy, and so does `clowctl deploy` on the machine that built them, which
also trims the docker build cache to `--keep-cache` (20GB). `--no-gc` skips the local part;
`clowctl gc --local` does it on demand.

### deploy.yml fields

| Field | Meaning |
|---|---|
| `path`, `build`, `dockerfile`, `build_args` | local build: `build` runs with `sh -c` in `path` (`${ENV}` is replaced; on Windows the sh of Git for Windows), then `docker build` with `path` as context |
| `image` | prebuilt image pulled by the server instead of building |
| `port`, `health` | container port; `health: /health` or `{path, interval, timeout, successes}` gates the switch |
| `memory`, `replicas` | container memory limit (required when the project has a quota); number of copies behind one upstream. Every container also gets `limits.pids` (1024) and `limits.cpus` from platform.yml, `no-new-privileges` and no `NET_RAW` |
| `drain`, `stop_grace`, `switch` | how long old copies keep serving; SIGTERM grace; `stop-first` for services that must not run twice |
| `sleep_after` | `15m`: stop the containers after this long without a request and start them on the next one, which waits; 1m to 7 days, off by default ([below](#services-that-sleep)) |
| `domains` | per env: `{prod: [api.example.com]}`; must be allowed for the project on the server |
| `routes` | `{path, service, plugin, timeout, buffering, max_body}`; `service` routes a path to another service, `plugin` a folder (`/_ota/`) to a server plugin's public routes on the service's own domains ([docs/plugin-dev.md](docs/plugin-dev.md#on-a-projects-domains)) |
| `tls: direct` | domain not behind Cloudflare: clowdr gets a Let's Encrypt certificate. Without it the domain answers only connections from `trusted_proxies` (Cloudflare by default), so the site cannot be reached past Cloudflare by the server's IP |
| `max_body`, `timeout`, `nginx_extra` | nginx limits; raw snippet (only if the admin allowed it): headers, `proxy_*` tuning, `return`/`rewrite`/`set`, `location`/`if` blocks; `proxy_pass` only to `http://<project>__<service>`; file directives (`root`, `alias`, `include`, logs, certificates) are refused |
| `volumes` | named volumes `name:/path[:ro]`, never removed automatically |
| `env` | names whose values are set with `clowctl env set` |
| `migrate` | `{dockerfile, build, build_args, command, user, timeout, memory}`: a migrate image built and pushed with the service and run on the server before the new release starts; a failure keeps the old release serving ([docs/migrations.md](docs/migrations.md)) |
| `plugins` | `{<plugin>: {…, envs}}`: a block for each server plugin that hooks into the service's deploys, read by the plugin, not by clowdr; `envs` limits it ([docs/plugin-dev.md](docs/plugin-dev.md#deploy-hooks)). `indexnow:` is the older form of `plugins.indexnow` ([docs/plugins/indexnow.md](docs/plugins/indexnow.md)) |
| `uses`, `expose_to` | addons the service sees; projects whose network the service joins, so their services reach it as `<project>-<service>` |
| `accept_from` (top level) | projects allowed to join this project's network with `expose_to`; without it their deploy is refused, and dropping a project from the list disconnects its running containers |
| `analytics` (top level) | product analytics: the S3 archive, the Telegram digest and install notifications, who counts as a test person ([docs/analytics.md](docs/analytics.md)); `clowctl apply` sends it |

All commands: `clowctl --help`.

## Logs and traces

Services only write to stdout. Plain lines are the log (`clowctl logs`); JSON lines starting with
`{"$":"trace"` are trace records, kept in a separate stream: one trace per request or job run,
with model calls, outgoing HTTP, SQL and log lines in order.

```sh
clowctl trace ls --since 2h --errors
clowctl trace show <traceId>
clowctl sdk install        # clowdr-node, served by the server itself, into vendor/clowdr (or from npm: @veksa/clowdr-node)
```

Record format, the Node package and how to wire a service: [docs/tracing.md](docs/tracing.md).

Metrics go the same way: one JSON point per series per minute on stdout, plus CPU and memory of
every container sampled by clowdr. `clowctl metrics ls`, `clowctl metrics show <name> --by <label>`;
format and the Node API: [docs/metrics.md](docs/metrics.md). CPU profiles of a Node service:
`clowctl profile <service> --seconds 30`, no endpoint needed.

Product analytics is the third stream: lines starting with `{"$":"analytics"` are product events
(installs, screens, purchases). clowdr links devices to persons, decides installs and reinstalls,
keeps daily rollups, archives to the project's S3 bucket and sends a daily, weekly or monthly Telegram digest.
`clowctl analytics trends|funnel|retention|installs|person …` once the `analytics`
[server plugin](docs/plugin-host.md) is installed (`clowctl plugin install analytics`; upgrading
from 0.9.x installs it and moves the data by itself); format, config and secrets:
[docs/analytics.md](docs/analytics.md).

Removing a service (`clowctl rm`) deletes its logs, traces, metrics and raw analytics records;
removing a project (`clowctl project rm`) deletes all of the project's, its access log and
analytics rollups included, so a new project of the same name starts with no history.

## npm packages

The `npm` [server plugin](docs/plugin-host.md) serves a private npm registry on the deploy host at
`https://deploy.example.com/npm/`, for scoped packages only; the `npm:` section of `platform.yml`
installs it, and upgrading from 0.9.x moves the registry into it by itself. Every request needs an npm token; reads, publishes and token changes go to an
audit log. Publishing is off until `npm: {publish: true}` in `platform.yml`; `keep` (3) and
`grace` (14d) set how many versions retention keeps and how long a dropped one stays deprecated
before it is deleted.

```sh
clowctl npm login --scope @acme                        # token for this machine -> ~/.yarnrc.yml, ~/.npmrc
clowctl npm setup --scope @acme                        # map the scope in the project's .yarnrc.yml
clowctl npm publish --tag latest                       # packs with the project's npm or yarn
clowctl npm check                                      # locked versions current, every private scope mapped
clowctl npm token ls | revoke <name> | rotate [--now]
clowctl npm audit --package @acme/tool --since 24h
```

`npm check` reads `yarn.lock` (yarn 1 and 2+), `package-lock.json` and `npm-shrinkwrap.json`,
counts aliases (`"tool": "npm:@acme/tool@^1"`) by their real name and reports a pnpm or bun
lockfile as unreadable. It guards only scopes known to be private, those of your `npm login` and
those the project maps to a clowdr registry: on a machine with neither it guards nothing.
`clowctl deploy` runs `npm check` first in a project that uses a scope mapped to clowdr;
`--allow-outdated` deploys anyway and marks the release in `clowctl releases`. Every command warns
when the local npm token expires within 30 days.

Tokens and scopes, CI tokens, retention, the audit log, storage and upgrading:
[docs/npm.md](docs/npm.md).

## Claude Code plugins

The registry doubles as a private Claude Code plugin marketplace: a package whose `package.json`
says `"claude-plugin": true` and that holds `.claude-plugin/plugin.json` (named like the package
without its scope, at the package's version) is listed in
`https://deploy.example.com/plugins/marketplace.json` and served as a zip with its sha256. A token
needs `plugins:read` and read rights on the package; it sees only what it may read.

```sh
clowctl npm login --scope plugins:read --scope @acme  # a token that may see @acme's plugins
clowctl npm marketplace setup                          # the marketplace in ~/.claude/settings.json
claude                                                 # start it once, so it adds the marketplace
claude plugin install tool@clowdr-example-com
clowctl npm marketplace ls
```

`setup` stores no token in Claude Code's settings: Claude Code runs `clowctl npm marketplace headers`,
which prints the machine's npm token, on every fetch. A plugin name never passes from one package
to another: two packages a token reads that have ever been plugins of one name are both left out
for that token, so no scope can replace another's plugin. Publish rules,
the marketplace name, the zip format and access: [docs/plugins.md](docs/plugins.md).

## Server plugins

A feature not everybody needs runs as a plugin: an image the admin installs, which clowdrd runs as
a locked-down container (no network unless granted, read-only, its own memory limit) and passes
the requests of its routes and the project events it asked for. A server without plugins pays
nothing for them.

clowdr's own are installed by name: clowdrd downloads the one of its version from its release,
checks its signature, builds its image on the server and upgrades it with clowdrd.

| Official plugin | |
|---|---|
| `npm` | the private npm registry and the Claude Code marketplace (`npm:` in `platform.yml` installs it) |
| `analytics` | product analytics (`analytics:` installs it) |
| `telegram` | the server's alerts and other plugins' notifications to a Telegram chat; without a plugin that delivers them, alerts show only in `clowctl events` |
| `indexnow` | submits a site's pages to IndexNow after each deploy |

Public plugins come from any registry; a private one is pushed to the server's own registry and
never leaves it.

```sh
clowctl plugin install telegram --env TELEGRAM_TOKEN=… --env TELEGRAM_CHAT_ID=…
clowctl plugin install ota --push ota-plugin --grant http:public,http:project --memory 24m
clowctl plugin ls                 # state (running, sleeping, down), reserve/limit
clowctl plugin upgrade ota --push ota-plugin
clowctl plugin history
```

Capabilities and the container: [docs/plugin-host.md](docs/plugin-host.md); the protocol, the Go SDK and how to develop one: [docs/plugin-dev.md](docs/plugin-dev.md).

## How a deploy works

1. `build` and `docker build --platform linux/amd64` run on your machine.
2. `docker push` sends only the layers the server does not have yet.
3. With a `migrate` block, clowdrd runs the migrate image once and waits for exit 0; anything
   else fails the deploy here, with the old release untouched ([docs/migrations.md](docs/migrations.md)).
4. clowdrd starts the new containers next to the old ones and waits until `health` answers.
   If health fails, the new containers are removed and the old ones keep serving.
5. The nginx upstream switches (`nginx -t`, then a graceful reload). nginx resolves container
   names only after a reload, so the new containers first serve next to the old ones for a
   second, until nginx has their addresses, and then take the traffic alone. The old containers
   are drained and removed.
6. The current and previous images are kept for an instant rollback; older ones are removed.
7. The plugins in the service's `plugins` block run their live hooks, such as the indexnow
   plugin submitting the sitemap to IndexNow; their lines show in the output. A failure is a `!`
   line: the release is live either way ([docs/plugin-dev.md](docs/plugin-dev.md#deploy-hooks)).

When there is not enough memory for two copies (or with `switch: stop-first`), the old copy is
stopped first and started again if the new one fails.

## Services that sleep

A service used a few times a day, such as an admin panel, can give its memory back in between:

```yaml
services:
  admin:
    port: 3000
    health: /health
    sleep_after: 15m
```

After 15 minutes without a request clowdrd stops its containers; `ps`, `top` and `status` show
`sleeping`. The next request starts them, waits until `health` answers and is then served, so its
visitor waits as long as the service takes to start. Requests that arrive together wait for the
same start. If the service is not up in 30 seconds, or does not start at all, they get a 503 with
`Retry-After`; a failed start is an alert, and is tried again after 15 seconds at the earliest.

- An open request or WebSocket keeps the service awake, however long it lasts. So does every
  request nginx passes to it: a bot's or an uptime check's wakes it like any other.
- Sleeping is not stopped: the service stays in nginx and its memory still counts towards the
  project's quota and the room for a deploy, so it always has room to wake. The memory it gives
  back is the server's, for its page cache and peaks.
- `deploy`, `rollback`, `restart`, `scale`, `start`, `exec` and `project rename` wake it. A deploy
  that fails leaves it asleep. A restart of clowdrd leaves it asleep too, and starts the idle time
  of the others again.
- It needs a `port`, a `health` path, and a domain or another service's route that leads to it.
  `expose_to`, a `proxy_pass` in its `nginx_extra` and a timeout of 30 seconds or less are refused.
  A `proxy_pass` to it in another service's `nginx_extra` gets a 502: use `routes`.
- Not for a service that works between requests (timers, queues): it does not while it sleeps. A
  request another container sends to it directly (`http://admin:3000`) neither wakes it nor keeps
  it awake.
- Its requests go through clowdrd, which counts them. While clowdrd restarts (an update) they get
  the 503 too, and an open WebSocket is cut and has to reconnect. That takes a second, or up to 30
  when clowdrd still finishes requests or removes the old containers of a deploy.

What it costs: one look at the services in the state every 30 seconds, and 64 KB of nginx memory for
each service that uses it. Services without `sleep_after` are served by nginx alone, as before.

## Development

```sh
go test ./...
go build -o bin/clowctl ./cmd/clowdr
GOOS=linux go build -o bin/linux/clowdrd ./cmd/clowdr
test/e2e/build-plugins.sh bin/linux/plugins     # the official plugins of this build
sudo sh install.sh --binary bin/linux/clowdrd --plugins bin/linux/plugins
```

A build that is not a release does not download its official plugins: it takes them from
`/usr/local/lib/clowdr/plugins`, where `install.sh --plugins` puts them. The script builds for
this machine's architecture; for a server of another one, set it on both builds
(`GOARCH=amd64`).

`examples/shop` is a minimal project. `test/e2e/run.sh` deploys it on a real Linux host with
Docker 29 (installs clowdrd system-wide, takes ports 80/443/7443): deploys under load with zero
failed requests, a failed health check, rollback, scale, restarts, logs. CI runs it on every
push; fuzz targets (`go test -fuzz`) run nightly.

`test/e2e/npm.sh` does the same for the npm registry (the npm plugin): install with a domain whose certificate
comes from Pebble (Let's Encrypt's test CA) through clowdrd's own ACME flow, then real npm and
yarn 4 over nginx and TLS (login, publish, re-publish, dist-tags, installs, audit, retention,
rotation, revocation) and an access matrix with curl: no, garbage, expired, revoked, project
and admin tokens, a token of another scope, `%2f`, dot segments, double encoding, guessed
tarball URLs, the ACME path, the brute-force limit, and no token in any log. It then publishes a
Claude Code plugin and checks its marketplace entry, the zip and its sha256, `clowctl npm marketplace
setup` with the headers helper it writes, and the 401 and 404 answers for under-scoped tokens.

### Local stand

`test/stand/stand.sh` runs a whole server on your own Docker (Colima on macOS): an Ubuntu
container with systemd and Docker inside, `deploy.127-0-0-1.sslip.io` with Pebble
certificates, published on 127.0.0.1 only (11500 HTTPS, 11501 HTTP, 11502 the API port).

```sh
test/stand/stand.sh           # from scratch: build the stand, then the scenario
test/stand/stand.sh shell     # a shell on the stand host (clowctl, docker, journalctl)
test/stand/stand.sh down      # remove it
STAND_NEW_VERSION=v0.4.0 test/stand/stand.sh   # upgrade to that release with install.sh, not to the working tree
```

The scenario (`test/stand/scenario.sh`) installs the last release and deploys the example,
upgrades to a build of the working tree and checks that releases, tokens, images and the site
survive, logs in to npm, publishes and installs with yarn 4 and npm, runs a full `clowctl deploy`
with the package check, rotates the token, rolls back to the release and upgrades again. Two
things the rollback shows: a release before npm refuses the `npm:` section of `platform.yml`
(unknown keys are an error), so remove it before going back; and on its next deploy of a
service the old release rewrites the releases it touches (the one it replaces and the ones it
garbage-collects) with the fields it knows, so their `allow-outdated` marks are gone; older
entries keep theirs. One run at a time (a second is refused while the first holds the lock);
Ctrl-C removes the stand unless `KEEP=1`, a failed run leaves it up to look at. The stand
touches only what it names: the container `clowdr-stand-host`, the volumes
`clowdr-stand-docker`, `clowdr-stand-containerd` and `clowdr-stand-gomod`, and the image
`clowdr-stand-ubuntu`; it never stops Docker or other containers. The base image
`ubuntu:24.04` and the build cache stay with the rest of your Docker cache. The container runs
`--privileged` (systemd, Docker and iptables inside it need that), so it can change kernel
state of the VM that runs your Docker, such as sysctls and loaded modules.

License: Apache-2.0.
