# IndexNow

[IndexNow](https://www.indexnow.org) lets a site tell search engines which of its pages changed,
so they crawl them now instead of on their next visit. Bing, Yandex, Seznam and Naver read it;
Google does not. With an `indexnow` block, `clowctl deploy` and `clowctl rollback` submit every
URL of the service's sitemap once the release is live.

```yaml
services:
  web:
    port: 8080
    domains: { prod: [example.com, www.example.com] }
    indexnow:
      key: 3f6c1a9e0b7d4c2a8e5f1b6d9c0a7e3b   # required: 8-128 of [A-Za-z0-9-]
      sitemap: /sitemap.xml                  # default
      host: example.com                      # default: the first domain of the env without a wildcard
      envs: [prod]                           # default: every env where the service has domains
```

- `key` is public by design: anyone can read it at `https://<host>/<key>.txt`, which is how
  IndexNow checks that the submission comes from the site. Any random string will do; without
  one, deploy.yml is refused with a freshly generated key to copy.
- `host` has to be one of the service's domains in each of `envs`, and not a wildcard. It is the
  domain the site is served from: when the first domain only redirects to the site (say
  `example.com` to `www.example.com`), set `host`. A redirecting host is refused with a `!` line
  that says where it points, as IndexNow does not follow redirects either.
- The block needs a web service: `port` and at least one domain in each of its envs.

## The key file

clowdrd 0.9.0 and newer serve the key file on every domain of the service from nginx:
`location = /<key>.txt` answers `200` with the key, so the site does not ship it. An older
clowdrd does not know the field: clowctl leaves it out of the spec, warns once, and the site
has to serve `/<key>.txt` itself (for example `public/<key>.txt`). When clowctl cannot ask the
server what it supports, the deploy stops rather than leave the key out.

A rollback restores the spec of the release it goes back to, key file included: going back to a
release deployed before the `indexnow` block takes the file away until the next deploy, and
clowctl says so.

## What a submission does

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
✓ web r12 live in 41.2s
→ web: IndexNow example.com, 57 URLs from /sitemap.xml
✓ web: IndexNow accepted 57 URLs (202)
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

`clowctl indexnow` exits with 1 when the submission did not go through. `--no-indexnow` on
`deploy` and `rollback` skips the submission; `apply` never submits.

## Cost

clowctl does the work on the developer's machine. On the server the key file is one exact
`location` per domain in the generated nginx config: no memory or disk at idle.
