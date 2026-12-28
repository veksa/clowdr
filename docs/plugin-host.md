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
plugin is installed or upgraded; if it cannot, the plugin keeps running its old version,
`clowctl platform status` says so, and an alert goes out (`clowctl events`, and a notification).
So does one for a plugin that does not start, or does not install as `platform.yml` declares it. A clowdrd built from a working tree takes the binaries from
`/usr/local/lib/clowdr/plugins` instead:

| Official plugin | What it does |
|---|---|
| [`telegram`](plugins/telegram.md) | delivers notifications (the server's alerts among them) to a Telegram chat |
| [`indexnow`](plugins/indexnow.md) | submits a site's pages to IndexNow after each deploy, and serves its key file |
| [`analytics`](analytics.md) | product analytics: follows the projects' analytics streams, keeps an index, rollups, an S3 archive, a daily, weekly or monthly digest and install notifications |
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
| `sites:read` | reading the server's own sites through its nginx (host API `fetch`), with no network. The request comes from 127.0.0.1 with no headers of the plugin's: a site that shows the host more than a visitor shows it to the plugin too |
| `logs:read` | listing, reading and following the projects' streams (app, trace, metric, analytics, access) through the host API; never the server's own |
| `logs:write` | appending to the projects' analytics streams (records brought in from elsewhere); no other kind |
| `net:egress` | a network with a way out; without it the container has only its loopback |

## The container

| | |
|---|---|
| name, volume | `clowdr-plugin-<name>` |
| socket | `/run/clowdr/sock/plugin.sock` (`$CLOWDR_SOCKET`); the plugin creates it, in the one folder of `/run/clowdr` it may write to |
| data | `/data` (`$CLOWDR_DATA`), a volume that survives upgrades. Docker gives a new volume the owner of the image's `/data`: an image that runs as another user than root has `/data` owned by that user (`COPY --chown=65534:65534 data /data`) |
| root file system | read-only; `/tmp` is a 16 MB tmpfs |
| limits | `--memory`, `limits.pids` and `limits.cpus` of `platform.yml`; no capabilities at all (even as root in the container it cannot `chown` or override file permissions), `no-new-privileges` |
| network | none, or Docker's bridge with `net:egress` |
| host API | `/run/clowdr/host.sock` (`$CLOWDR_HOST`), served by clowdrd |
| environment | `CLOWDR_PLUGIN`, `CLOWDR_SOCKET`, `CLOWDR_HOST`, `CLOWDR_DATA`, `CLOWDR_DOMAIN` (the server's `domain`), `CLOWDR_CONFIG` (the `config` of `platform.yml`'s `install:`, JSON), `GOMEMLIMIT` (85% of the limit, so a Go plugin collects garbage before the kernel kills it), unless an `--env` sets it, and every `--env` |
| output | `clowctl plugin logs`; Docker keeps two files of 5 MB |
| restart | `unless-stopped`; clowdrd starts the installed plugins as it starts, in the background, beside nginx and the services |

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
second it takes to start. A sleeping plugin takes no memory, but its reserve still counts when a
deploy checks for room, so it has the room to wake; `clowctl plugin ls` shows it as `sleeping`. npm, telegram and indexnow are on demand; analytics, which follows
the streams, is not. In Go: `pluginsdk.Plugin{OnDemand: true}`.

On the host, the plugin's folder is `/run/clowdr-plugins/<name>`, in a folder only root reaches,
so no local user talks to a plugin or acts as one. The plugin writes only to its `sock/`, and
clowdrd connects to `plugin.sock` without following a link put there instead.

## Writing a plugin

The protocol, the host API, the Go SDK and how to develop one: [plugin-dev.md](plugin-dev.md).

## Cost

clowdrd itself: one record per plugin, the last 1000 entries of `plugin history`, a one-minute
and an hourly timer, and a listening socket per plugin for the host API; nothing for a server
without plugins. Each plugin is its own process; what counts against the server when a deploy
checks for room is its reserve, asleep or not:

| Official plugin | Limit | Reserve | Idle (running) | Asleep when idle | Disk |
|---|---|---|---|---|---|
| `npm` | 192 MB | 16 MB | ~6 MB | yes, after 10 min | image ~8 MB, the packages |
| `analytics` | 160 MB (`rollup_cache` + 96 MB) | 32 MB | ~6 MB, plus the rollup cache as queries fill it (≤ 64 MB) | no: it follows the streams | image ~9 MB, index and rollups |
| `telegram` | 16 MB | 8 MB | ~6 MB | yes, after 10 min | image ~7 MB |
| `indexnow` | 32 MB | 8 MB | ~6 MB | yes, after 10 min | image ~8 MB, a key per project |

Measured on Docker 29 (arm64), RSS of the container at rest. A woken plugin runs for 10 minutes
after its last call. Each running container also has its containerd shim, a few MB outside the
container.

## Rolling back to 0.9.x

clowdrd 0.9.x has no plugins. Before installing it again:

- Take out of `platform.yml` what it refuses: `install:`, and `npm.marketplace` (write it as
  `plugins:` again, which both read).
- Its plugin containers keep running, unknown to it, and keep their memory: remove them with
  `docker ps -q --filter label=clowdr.role=plugin | xargs -r docker rm -f`. Their volumes stay
  (`clowdr-plugin-<name>`) for the next upgrade, which finds the data in them.
- 0.9.x serves the npm registry and analytics from its own copy, as it was at the upgrade: what
  was published or indexed since is in the plugins' volumes only, and comes back with them.
- Back on 0.10, the plugins serve their volumes again. The analytics plugin reads back the records
  0.9.x took from the streams. What was published to the registry under 0.9.x stays in clowdrd's
  own state: `clowctl platform status` says so, and those versions are published again (or, when
  the plugin took nothing new, `clowctl plugin rm npm --purge` and a restart of clowdrd move the
  whole registry again).
- Once no rollback to 0.9.x is wanted, its copy can go: `sudo rm -r /var/lib/clowdr/npm
  /var/lib/clowdr/analytics`. On one disk with the volumes it frees little: the tarballs and
  rollups are hard links the plugins share, and only the databases were copied. The registry's
  records stay in clowdrd's `state.db`, a few kilobytes per version.
