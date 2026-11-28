# Database migrations

A service can bring its own **migrate image**: a small image that holds the migration tool and
the migrations, built and pushed with the service and run on the server, next to the service,
before the new release starts. The database only has to let the clowdr server in; nothing runs
migrations from a developer's machine.

```yaml
services:
  api:
    path: api
    port: 3000
    env: [DATABASE_URL]
    migrate:
      dockerfile: Dockerfile.migrate   # required, relative to path
      build: yarn prisma generate      # optional, runs in path before docker build
      build_args: { NODE_ENV: production }
      command: [node, migrate.mjs]     # optional, overrides the image's CMD
      user: "1000"                     # optional, overrides the image's USER
      timeout: 10m                     # default 10m, at most 2h
      memory: 256m                     # default 256m
```

A service without a `migrate` block deploys exactly as before.

## How a deploy runs it

1. `clowctl deploy` builds the service image and the migrate image (same context directory,
   same platform, same tag: the git commit) and pushes both. The migrate image goes to
   `<project>/<service>/migrate:<tag>` in the clowdr registry.
2. clowdrd runs the migrate image once with `CLOWDR_MIGRATE_ACTION=apply`. Its output streams
   into the deploy output and the service's log (`clowctl logs api --release r12`, shown as
   container `…-r12-migrate`).
3. Exit code 0: the new release starts, passes health and takes the traffic as usual.
   Anything else — a non-zero exit, the timeout, an out-of-memory kill — fails the deploy before
   the new release starts. The running release is not touched; the error names the cause and
   carries the last 20 lines of output.

Migrations of one project never run at the same time, even for different services (they usually
share a database): a second run waits and says so.

`clowctl rollback` and `clowctl restart` never run migrations and never revert them: the schema
stays as the newest release left it. **Migrations must be additive and backward-compatible** —
the previous release must keep working on the new schema (add a column, backfill, deploy the
code that uses it; drop the old column in a later release). A rollback past a breaking
migration needs a new forward migration, not a rollback.

## Running it by hand

```sh
clowctl migrate status api -e prod                  # read-only: what is applied, what is pending
clowctl migrate apply api -e prod                   # apply again, e.g. after fixing the database
clowctl migrate status api -e prod --commit 1a2b3c4 # the image of an older release still kept
```

`clowctl migrate` uses the project token and the same authenticated API as a deploy; it runs
the migrate image of the current release (or of the newest kept release of `--commit`) with the
env the service has now. `apply` is recorded in `clowctl events`; `status` is not.

A migrate run reports its own result: a failure (a non-zero exit, a timeout, an OOM kill) is the
error of the deploy or of `clowctl migrate`. The monitor ignores migrate containers, so their exits
are never `crash`, `oom` or `restart-loop` events and send no alert.

## The image contract

| | |
|---|---|
| Action | `CLOWDR_MIGRATE_ACTION` is `apply` or `status`. `status` must not write anything. |
| Result | exit 0 = done (for `status`: up to date); anything else = failure. |
| Env | exactly the env the service gets: values set with `clowctl env set`, `REDIS_URL` with the redis addon, `CLOWDR_PROJECT`, `CLOWDR_SERVICE`; plus `CLOWDR_RELEASE` (the release number). Nothing secret belongs in the image or in deploy.yml. |
| Filesystem | the root is read-only; `/tmp` is a 64 MB tmpfs. Install everything at build time: nothing is downloaded at run time. |
| User | the image's `USER`; an image that runs as root runs as `nobody` (65534) with `HOME=/tmp`. |
| Network | the project's network: it reaches what the service reaches (the database, addons). |
| Output | stdout/stderr, one event per line. |

## Security properties

- **Never exposed.** No ports, no domain, no nginx route, no network alias: nothing can connect
  to it. There is no new public entry point; `clowctl migrate` goes through the existing API
  with the project's token, and only an image this project pushed for that release can run.
- **Locked down.** Read-only root with a `nosuid,nodev` `/tmp`, `no-new-privileges`, every
  capability dropped, non-root, the memory limit from `migrate.memory`, the platform's pids and
  CPU limits, no restart.
- **Bounded.** The run is killed at `migrate.timeout`. The container is removed after every run
  — success, failure or timeout — and clowdrd removes any left by a crash when it starts.
- **Secrets stay out of the output.** Before a line reaches the deploy output, the log or the
  error, clowdrd masks the values of the env the container got (6 characters or longer),
  passwords in URLs (`postgres://user:<redacted>@host`, `postgresql://`, `mysql://`, …),
  `password=…`/`secret: …`/`token=…` pairs and secret query parameters. Masking is a safety
  net: a migration tool should not print secrets to begin with.

## Cost

Nothing at idle: no process, goroutine or container runs between deploys. On disk the server
keeps the migrate images of the current and previous releases (and of a release being deployed)
and removes older ones with their service images. A run uses up to `migrate.memory` while it
lasts; keep it within the project's memory quota.

## Requirements

clowdrd 0.7.0 or newer (`clowctl version` shows the server's version). `clowctl deploy` refuses to
deploy a service with a `migrate` block to an older server rather than skip its migrations.

## Example: Prisma on Node

The migrate image needs node, a pinned Prisma CLI, the schema and the SQL migrations — not the
application.

`api/Dockerfile.migrate`:

```dockerfile
FROM node:24-alpine
# The schema engine links against OpenSSL.
RUN apk add --no-cache openssl
WORKDIR /migrate
# Pinned to the version the application uses; engines are downloaded now, not at run time.
RUN npm install --no-save --no-audit --no-fund prisma@6.19.0 && npm cache clean --force
COPY prisma ./prisma
COPY migrate.mjs ./
ENV PRISMA_HIDE_UPDATE_MESSAGE=1
USER node
CMD ["node", "migrate.mjs"]
```

`api/migrate.mjs`:

```js
import { spawnSync } from 'node:child_process';

const commands = {
  apply: ['migrate', 'deploy'],   // applies pending migrations, never resets
  status: ['migrate', 'status'],  // read-only; exits 1 when migrations are pending
};
const args = commands[process.env.CLOWDR_MIGRATE_ACTION];
if (!args) {
  console.error(`unknown CLOWDR_MIGRATE_ACTION: ${process.env.CLOWDR_MIGRATE_ACTION}`);
  process.exit(2);
}
// DATABASE_URL is a service env value (clowctl env set api DATABASE_URL=...). A service that
// assembles its database URL from other settings does the same here before running Prisma.
const r = spawnSync('node_modules/.bin/prisma', [...args, '--schema', 'prisma/schema.prisma'], {
  stdio: 'inherit',
});
process.exit(r.status ?? 1);
```

Both Dockerfiles share the build context (`path`); a `Dockerfile.migrate.dockerignore` next to
`Dockerfile.migrate` replaces `.dockerignore` for the migrate build only. Try the image locally
before the first deploy:

```sh
docker build -f api/Dockerfile.migrate -t api-migrate api
docker run --rm --read-only --tmpfs /tmp --cap-drop ALL \
  -e CLOWDR_MIGRATE_ACTION=status -e DATABASE_URL=postgres://app:app@host.docker.internal:5432/shop api-migrate
```
