# The indexnow plugin

[IndexNow](https://www.indexnow.org) lets a site tell search engines which of its pages changed,
so they crawl them now instead of on their next visit. Bing, Yandex, Seznam and Naver read it;
Google does not. The official `indexnow` plugin (`plugins/indexnow`) submits every URL of a
service's sitemap once a release of it is live, after `clowctl deploy` and `clowctl rollback`.
It is an ordinary plugin on the [deploy hooks](../plugin-dev.md#deploy-hooks).

```sh
clowctl plugin install indexnow     # once per server
```

```yaml
services:
  web:
    port: 8080
    domains: { prod: [example.com, www.example.com] }
    plugins:
      indexnow:
        key: 3f6c1a9e0b7d4c2a8e5f1b6d9c0a7e3b   # required: 8-128 of [A-Za-z0-9-]
        sitemap: /sitemap.xml                  # default
        host: example.com                      # default: the first domain of the env without a wildcard
        envs: [prod]                           # default: every env
```

The block from before the plugin, `indexnow:` right in the service, still works: it is
`plugins.indexnow`, by default in the envs where the service has domains. A deploy with either
is refused while the plugin is not installed.

- `key` is public by design: anyone can read it at `https://<host>/<key>.txt`, which is how
  IndexNow checks that the submission comes from the site. Any random string will do; without
  one, deploy.yml is refused with a freshly generated key to copy.
- `host` has to be one of the service's domains in each of `envs`, and not a wildcard. It is the
  domain the site is served from: when the first domain only redirects to the site (say
  `example.com` to `www.example.com`), set `host`. A redirecting host is refused with a `!` line
  that says where it points, as IndexNow does not follow redirects either.
- The block needs a web service (`port`). In an env where the service has no domain it does
  nothing.

## Upgrading from 0.9

Before 0.10.0 clowdrd submitted the sitemaps itself. Since, nothing is submitted, and a deploy of
a service with an `indexnow` block is refused, until the plugin is installed: run
`clowctl plugin install indexnow` once after the upgrade. The key file of a release deployed
before keeps being served by nginx, from that release, so a rollback to it still passes
IndexNow's check.

## The key file

The plugin claims `/<key>.txt` on every domain of the service when it is deployed (an exact
route of the release): nginx passes it to the plugin, which answers `200` with the key, so the
site does not ship it. It answers only for keys a deploy of that project named; a rollback to a
release deployed before the block takes the route away with it.

## What a submission does

The plugin reads the site through the server's own nginx (`sites:read`), so no request leaves
the server but the submission (`net:egress`).

1. `GET https://<host>/<key>.txt`, without following redirects. It has to answer `200` with the
   key (whitespace around it is fine), as IndexNow will check; otherwise nothing is submitted.
2. `GET https://<host><sitemap>`. A `<urlset>` gives its URLs; a `<sitemapindex>` gives the URLs
   of the sitemaps it lists on the same host, one level deep. URLs on other hosts are left out
   and counted. A sitemap is read up to 50 MB and 50,000 entries, URLs of 2,048 characters or
   more are left out, and a run submits at most 50,000 URLs; each cut is a `!` line.
3. `POST https://api.indexnow.org/indexnow` with `{host, key, keyLocation, urlList}`, 10,000 URLs
   per request. `200` and `202` mean accepted.

The whole run takes at most 30 seconds and is not retried. Reading the key file and the sitemaps
stops after 20 of them, so that a slow sitemap still leaves time to submit what was read. With
several services, each one's submission runs right after it is live, before the next service
deploys. Its output:

```
  indexnow: → web: IndexNow example.com, 57 URLs from /sitemap.xml
  indexnow: ✓ web: IndexNow accepted 57 URLs (202)
✓ web r12 live in 41.2s
```

Every problem is a `!` line — a missing key file, an unreadable sitemap, `403` (key not valid),
`422` (URLs not on the host), `429` (too many requests), a timeout — and the deploy still exits
with 0: the release is live either way.

## By hand

```sh
clowctl indexnow web -e prod                  # the whole sitemap again, e.g. after a failure
clowctl indexnow web /posts/new-post -e prod  # only these pages
clowctl indexnow -e prod                      # the only service with an indexnow block
```

`clowctl indexnow` runs in the plugin ([commands](../plugin-dev.md#commands)), with the block
of the service as deployed, and exits with 1 when the submission did not go through.
`--no-hooks` on `deploy` and `rollback` skips the submission (`--no-indexnow` still works);
`apply` never submits.

| Variable | |
|---|---|
| `INDEXNOW_ENDPOINT` | another endpoint (default `https://api.indexnow.org/indexnow`) |

## Cost

A container limited to 32 MB with 8 MB reserved, on demand: between deploys it is stopped and
counts nothing (it starts for a deploy, a key file request or `clowctl indexnow`, and idles at about
6 MB for the 10 minutes after). A key file of a few bytes per project in its volume. The run of a submission reads the sitemap into memory: some 100 bytes per URL.
