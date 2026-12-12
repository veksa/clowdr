#!/usr/bin/env bash
# The stand scenario. Runs as root inside the stand container (test/stand/stand.sh), a fresh
# Ubuntu host with systemd and Docker, the working tree mounted read-only at /src:
#   install the last release and deploy the example project; upgrade to a build of the working
#   tree and check that releases, tokens, images and the site survive; npm login, publish and
#   install with yarn 4 and npm; a full clowctl deploy with the package check; token rotation;
#   a Claude Code plugin: publish, clowctl plugins setup, its headers helper, the zip and its
#   digest; roll back to the release and upgrade again; a server plugin.
set -euo pipefail

SRC=/src
# shellcheck source=../e2e/pebble.sh
. "$SRC/test/e2e/pebble.sh"

OLD="${STAND_OLD_VERSION:-v0.3.1}"
# STAND_NEW_VERSION=v0.4.0 upgrades to that release with install.sh (download, signature check)
# instead of a build of the working tree. v0.4.0 itself fails nginx_follows_main_conf: it needs
# a hand reload of nginx after the upgrade.
NEW="${STAND_NEW_VERSION:-}"
# version_at_least A B: release A (v0.4.1) is B or later.
version_at_least() { [ "$(printf '%s\n%s\n' "$2" "$1" | sort -V | head -1)" = "$2" ]; }
# npm came with 0.4.0, the plugin marketplace with 0.5.0; a build of the working tree has both.
OLD_HAS_NPM=false
if version_at_least "$OLD" v0.4.0; then OLD_HAS_NPM=true; fi
# analytics came with 0.6.0 in clowdrd's core; a build of the working tree has it as a plugin
OLD_HAS_ANALYTICS=false
if version_at_least "$OLD" v0.6.0; then OLD_HAS_ANALYTICS=true; fi
NEW_HAS_PLUGINS=true
if [ -n "$NEW" ] && ! version_at_least "$NEW" v0.5.0; then NEW_HAS_PLUGINS=false; fi
BASE=127-0-0-1.sslip.io
API="https://deploy.$BASE"
REG="$API/npm/"
SITE="shop.$BASE"
W=/root/stand
export CLOWDR_CONFIG="$W/clowctl-config" CLOWDR_TOKEN="" COREPACK_ENABLE_DOWNLOAD_PROMPT=0 HOME=/root

step() { printf '\n\033[1m== %s\033[0m\n' "$*"; }
fail() {
	printf '\033[31mFAIL: %s\033[0m\n' "$*" >&2
	journalctl -u clowdrd -n 60 --no-pager >&2 || true
	restore_nginx_conf
	exit 1
}
# restore_nginx_conf: puts back and loads the nginx.conf nginx_follows_main_conf saved, if any,
# so a failed run leaves a working stand to look at.
restore_nginx_conf() {
	[ -f "$W/nginx.conf.good" ] || return 0
	cp "$W/nginx.conf.good" /etc/clowdr/nginx/nginx.conf &&
		docker exec clowdr-nginx nginx -s reload -c /etc/clowdr/nginx/nginx.conf >&2 || true
	rm -f "$W/nginx.conf.good"
}
within() { # within SECONDS CMD...: retry once a second
	local n=$1 i
	shift
	for i in $(seq "$n"); do
		if "$@" >/dev/null 2>&1; then return 0; fi
		sleep 1
	done
	"$@"
}
site() { curl -fsS --max-time 5 "https://$SITE/$1"; }
served() { [ "$(site release.txt 2>/dev/null)" = "$1" ]; }
admin() { clowctl --context stand "$@"; }
cc() { CLOWDR_TOKEN="$PROJECT_TOKEN" clowctl --context stand -e prod "$@"; }
code() { # code TOKEN URL: HTTP status of a GET with that bearer token ("" = none)
	if [ -n "$1" ]; then
		curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $1" "$2"
	else
		curl -s -o /dev/null -w '%{http_code}' "$2"
	fi
}
is_version() { [ "$(server_version 2>/dev/null)" = "$1" ]; }
server_version() { curl -fsS "$API/v1/version" -H "Authorization: Bearer $ADMIN" | jq -r .version; }
release() { # release TAG [deploy flags]: deploy web with release.txt = TAG
	local tag=$1
	shift
	echo "$tag" >web/public/release.txt
	cc deploy web --tag "$tag" "$@"
	within 30 served "$tag" || fail "$tag is not served"
}
# npm_block on|off: the npm section of platform.yml; releases before npm refuse unknown keys.
npm_block() {
	sed -i '/^npm:/,/^  publish:/d' /etc/clowdr/platform.yml
	[ "$1" = off ] || printf 'npm:\n  publish: true\n' >>/etc/clowdr/platform.yml
}
# install_and_wait VERSION INSTALL_ARGS... (VERSION as /v1/version says it: 0.3.1). The version
# is read through nginx on the deploy host, so this also checks that nginx passes the API to
# the new daemon; see nginx_follows_main_conf for what it cannot see.
# plugins_block on|off: the plugins section of platform.yml; releases before 0.5 refuse it.
plugins_block() {
	sed -i '/^plugins:/,/^  max_zip:/d' /etc/clowdr/platform.yml
	[ "$1" = off ] || printf 'plugins:\n  owner: Stand\n  max_zip: 8m\n' >>/etc/clowdr/platform.yml
}
install_and_wait() {
	local want=$1
	shift
	sh "$SRC/install.sh" --domain "$BASE" "$@" >/dev/null
	within 60 is_version "$want" || fail "the server is not $want"
}
publish_version() { # publish_version VERSION: with clowctl npm publish from $W/pkg
	(cd "$W/pkg" && jq --arg v "$1" '.version = $v' package.json >p.json && mv p.json package.json && clowctl --context stand npm publish)
}

rm -rf "$W"
mkdir -p "$W"
cd "$W"

step "pebble as the ACME server"
pebble_up "deploy.$BASE"
pebble_platform "$BASE"

step "install $OLD"
sh "$SRC/install.sh" --version "$OLD" --domain "$BASE" >/dev/null
ADMIN="$(cat /var/lib/clowdr/admin-token)"
within 60 curl -fsS -o /dev/null "$API/v1/version" -H "Authorization: Bearer $ADMIN" || fail "no certificate for deploy.$BASE"
[ "$(server_version)" = "${OLD#v}" ] || fail "the server is not $OLD"
clowctl context add stand "$API" --token "$ADMIN"

step "deploy the example on $OLD"
admin project create shop --domains "$SITE" --memory 256m
PROJECT_TOKEN="$(admin token create --project shop --env prod --name stand)"
cp -r "$SRC/examples/shop" "$W/shop"
cd "$W/shop"
sed -i "s|https://deploy.example.com|$API|; s|shop.example.com|$SITE|" deploy.yml
# the stand's architecture (arm64 on Apple silicon); not behind Cloudflare, so Pebble certifies it
sed -i "s|^    port: 8080|    port: 8080\n    platform: linux/$(dpkg --print-architecture)\n    tls: direct|" deploy.yml
release v1
release v2
RELEASES_BEFORE="$(cc releases web -o json | jq length)"
TOKENS_BEFORE="$(admin token ls -o json | jq -r '.[].name' | sort | tr '\n' ' ')"

# events_release TAG EVENT: deploy the events service, which prints one analytics record of
# EVENT and sleeps; analytics_seen EVENT: the project's analytics know EVENT.
EVENT_N=0
events_release() {
	EVENT_N=$((EVENT_N + 1))
	mkdir -p "$W/shop/events"
	grep -q '^  events:' "$W/shop/deploy.yml" || printf '  events:\n    path: events\n    memory: 16m\n    platform: linux/%s\n' "$(dpkg --print-architecture)" >>"$W/shop/deploy.yml"
	printf '{"$":"analytics","v":1,"id":"0193a000-0000-7000-8000-%012d","ts":"%s","e":"%s","d":"5d1c0000-0000-4000-8000-%012d","app":"mobile","pf":"android","env":"prod","src":"server"}\n' \
		"$EVENT_N" "$(date -u +%Y-%m-%dT%H:%M:%S.000Z)" "$2" "$EVENT_N" >"$W/shop/events/records.ndjson"
	printf 'FROM busybox:1.37\nCOPY records.ndjson /records.ndjson\nCMD ["sh", "-c", "cat /records.ndjson; exec sleep 2147483647"]\n' >"$W/shop/events/Dockerfile"
	(cd "$W/shop" && cc deploy events --tag "$1" --allow-outdated >/dev/null) || fail "deploy of the events service"
}
analytics_seen() { cc analytics catalog -o json 2>/dev/null | grep -q "\"$1\""; }

if $OLD_HAS_ANALYTICS; then
	step "analytics on $OLD"
	events_release e1 stand_before
	within 60 analytics_seen stand_before || fail "$OLD did not index the record"
fi

# legacy npm data: a registry $OLD serves itself (0.4.0 to 0.9.x), which the upgrade must move
# into the npm plugin. Its token and package are checked after every step that follows.
if $OLD_HAS_NPM; then
	step "an npm registry on $OLD"
	npm_block on
	systemctl restart clowdrd
	within 60 is_version "${OLD#v}" || fail "clowdrd is not back"
	LEGACY="$(curl -fsS -X POST -H "Authorization: Bearer $ADMIN" -d '{"name": "legacy", "scopes": ["npm:publish:@stand/*"]}' "$API/v1/npm/tokens" | jq -r .token)"
	[ -n "$LEGACY" ] && [ "$LEGACY" != null ] || fail "no npm token from $OLD"
	mkdir -p "$W/legacy"
	cat >"$W/legacy/package.json" <<EOF
{"name": "@stand/legacy", "version": "1.0.0", "main": "index.js", "publishConfig": {"registry": "$REG"}}
EOF
	echo 'module.exports = "kept";' >"$W/legacy/index.js"
	printf '%s:_authToken=%s\n' "${REG#https:}" "$LEGACY" >"$W/legacy/.npmrc"
	(cd "$W/legacy" && npm publish --loglevel=warn >/dev/null) || fail "npm publish on $OLD"
fi
# legacy_served: the package published on $OLD installs with its token.
legacy_served() {
	$OLD_HAS_NPM || return 0
	[ "$(code "$LEGACY" "$REG-/whoami")" = 200 ] || fail "the npm token of $OLD is refused"
	rm -rf "$W/legacy-app"
	mkdir -p "$W/legacy-app"
	cp "$W/legacy/.npmrc" "$W/legacy-app/.npmrc"
	printf '@stand:registry=%s\n' "$REG" >>"$W/legacy-app/.npmrc"
	(cd "$W/legacy-app" && npm init -y >/dev/null && npm install @stand/legacy --no-audit --no-fund >/dev/null) || fail "npm install of the package published on $OLD"
	[ "$(cd "$W/legacy-app" && node -p 'require("@stand/legacy")')" = kept ] || fail "the package published on $OLD changed"
}

# upgrade: to $NEW from GitHub Releases, or to a build of the working tree.
upgrade() {
	npm_block on
	if $NEW_HAS_PLUGINS; then plugins_block on; fi
	if [ -n "$NEW" ]; then
		install_and_wait "${NEW#v}" --version "$NEW"
	else
		install_and_wait stand-dev --binary "$W/clowdrd"
	fi
}
# nginx_follows_main_conf: the upgrade from $OLD reloads nginx anyway, because the project file
# of a direct-TLS domain changes too; a host whose projects render the same (no direct-TLS
# domains) gets nginx.conf changed alone, and 0.4.0 left nginx running the old one, so the API
# answered 404 through nginx until a hand reload. Put nginx on the deploy-host location of a
# release before 0.4.0 (no X-Clowdr-Via header), restart clowdrd and expect the API through
# nginx again with nothing else reloading it.
api_refused() { [ "$(code "$ADMIN" "$API/v1/version")" = 404 ]; }
nginx_follows_main_conf() {
	local want
	want="$(server_version)"
	cp /etc/clowdr/nginx/nginx.conf "$W/nginx.conf.good"
	sed -i '/X-Clowdr-Via deploy-host;/d' /etc/clowdr/nginx/nginx.conf
	docker exec clowdr-nginx nginx -s reload -c /etc/clowdr/nginx/nginx.conf || fail "hand reload failed"
	within 10 api_refused || fail "the API answers through a deploy host without X-Clowdr-Via: the check proves nothing"
	systemctl restart clowdrd
	within 60 is_version "$want" || fail "nginx still runs the old nginx.conf after clowdrd restarted (no reload)"
	grep -q 'X-Clowdr-Via deploy-host;' /etc/clowdr/nginx/nginx.conf || fail "clowdrd did not rewrite nginx.conf"
	rm -f "$W/nginx.conf.good"
}
if [ -n "$NEW" ]; then
	step "upgrade to $NEW"
else
	step "upgrade to the working tree"
	(cd "$SRC" && CGO_ENABLED=0 go build -buildvcs=false -trimpath -ldflags "-X main.version=stand-dev" -o "$W/clowdrd" ./cmd/clowdr)
	# the official plugins, where a clowdrd that is not a release takes them from (a release's
	# clowdrd downloads them from the release)
	mkdir -p /usr/local/lib/clowdr/plugins
	for p in analytics indexnow npm telegram; do
		(cd "$SRC" && CGO_ENABLED=0 go build -buildvcs=false -trimpath -ldflags "-s -w -X main.version=stand-dev" \
			-o "/usr/local/lib/clowdr/plugins/clowdr-plugin-${p}_linux_$(go env GOARCH)" "./plugins/$p")
	done
fi
upgrade
# the registry is the npm plugin's since 0.10.0: platform.yml's npm section installs it, from an
# image clowdrd builds of the plugin's binary
step "the npm plugin serves the registry"
npm_up() { case "$(code "" "$REG-/ping")" in 200 | 401) ;; *) return 1 ;; esac }
within 60 npm_up || fail "the npm plugin does not serve $REG"
if [ -z "$NEW" ]; then
	docker image inspect -f '{{index .Config.Labels "io.clowdr.binary"}}' "$(docker inspect -f '{{.Config.Image}}' clowdr-plugin-npm)" |
		grep -q "^$(sha256sum /usr/local/lib/clowdr/plugins/clowdr-plugin-npm_linux_* | cut -c1-64)$" || fail "the npm plugin does not run an image of its binary: $(docker images | grep clowdr.local)"
fi
legacy_served
if [ -z "$NEW" ]; then
	if $OLD_HAS_ANALYTICS; then
		step "the analytics plugin: what $OLD indexed moved into it, new records reach it"
		within 60 analytics_seen stand_before || fail "the analytics of $OLD did not move into the plugin"
	else
		step "the analytics plugin: installed by hand, new records reach it"
		admin plugin install analytics >/dev/null
	fi
	events_release e2 stand_after
	within 60 analytics_seen stand_after || fail "the analytics plugin did not index a new record"
fi
step "the API through nginx after clowdrd restarts on a changed nginx.conf alone"
nginx_follows_main_conf
served v2 || fail "v2 is not served after the upgrade"
[ "$(cc releases web -o json | jq length)" = "$RELEASES_BEFORE" ] || fail "releases lost in the upgrade"
[ "$(admin token ls -o json | jq -r '.[].name' | sort | tr '\n' ' ')" = "$TOKENS_BEFORE" ] || fail "tokens changed in the upgrade"
cc rollback web
within 30 served v1 || fail "the previous image is gone after the upgrade (rollback to v1)"
release v3

step "npm login and publish"
clowctl --context stand npm login --scope @stand --scope 'npm:publish:@stand/*'
grep -q "$REG" /root/.yarnrc.yml || fail "~/.yarnrc.yml has no token"
mkdir -p "$W/pkg"
cat >"$W/pkg/package.json" <<EOF
{"name": "@stand/hello", "version": "1.0.0", "main": "index.js", "publishConfig": {"registry": "$REG"}}
EOF
echo 'module.exports = "hello from the stand";' >"$W/pkg/index.js"
(cd "$W/pkg" && clowctl --context stand npm publish)
if (cd "$W/pkg" && clowctl --context stand npm publish >"$W/out" 2>&1); then fail "a re-publish of 1.0.0 was accepted"; fi
grep -q "already published" "$W/out" || fail "re-publish: $(cat "$W/out")"
(cd "$W/pkg" && jq '.version = "1.0.1"' package.json >p.json && mv p.json package.json && npm publish --loglevel=warn >/dev/null)

step "install with yarn 4 and with npm"
mkdir -p "$W/app"
cd "$W/app"
echo '{"name": "app", "private": true}' >package.json
corepack use yarn@4 >/dev/null
printf 'nodeLinker: node-modules\nenableTelemetry: false\n' >.yarnrc.yml
clowctl --context stand npm setup --scope @stand
yarn add @stand/hello@^1.0.0 >/dev/null
[ "$(node -p 'require("@stand/hello")')" = "hello from the stand" ] || fail "yarn 4 did not install the package"
mkdir -p "$W/app-npm"
cd "$W/app-npm"
printf '@stand:registry=%s\n' "$REG" >.npmrc
npm init -y >/dev/null
npm install @stand/hello --no-audit --no-fund >/dev/null
[ "$(node -p 'require("@stand/hello")')" = "hello from the stand" ] || fail "npm did not install the package"

step "a project pinned to yarn 4.14"
mkdir -p "$W/app-414"
cd "$W/app-414"
echo '{"name": "app-414", "private": true, "packageManager": "yarn@4.14.0"}' >package.json
printf 'nodeLinker: node-modules\nenableTelemetry: false\n' >.yarnrc.yml
clowctl --context stand npm setup --scope @stand
[ "$(yarn --version)" = 4.14.0 ] || fail "corepack did not run yarn 4.14.0"
yarn add @stand/hello@^1.0.0 >/dev/null || fail "yarn 4.14 with the settings npm setup wrote"

step "a full clowctl deploy checks the packages"
cd "$W/shop"
echo '{"name": "shop", "private": true}' >package.json
corepack use yarn@4 >/dev/null
printf 'nodeLinker: node-modules\nenableTelemetry: false\n' >.yarnrc.yml
clowctl --context stand npm setup --scope @stand
yarn add @stand/hello@1.0.0 >/dev/null
echo v4 >web/public/release.txt
cc deploy --tag v4
within 30 served v4 || fail "v4 is not served"
for v in 1.1.0 1.2.0 1.3.0; do publish_version "$v" >/dev/null; done
if cc npm check >"$W/out" 2>&1; then fail "npm check passed with a deprecated version locked"; fi
grep -q "@stand/hello@1.0.0 is deprecated.*yarn up @stand/hello" "$W/out" || fail "npm check: $(cat "$W/out")"
echo v5 >web/public/release.txt
if cc deploy --tag v5 >"$W/out" 2>&1; then fail "deploy went ahead with a deprecated version locked"; fi
grep -q "deploy anyway with --allow-outdated" "$W/out" || fail "deploy: $(cat "$W/out")"
cc deploy --tag v5 --allow-outdated
within 30 served v5 || fail "v5 is not served"
# captured first: with pipefail, grep -q leaving at the first match can kill clowctl with SIGPIPE
# while it still writes, and the pipeline then fails although the line was there
OUT="$(cc releases web 2>&1)" || fail "clowctl releases: $OUT"
grep -q "v5.*(allow-outdated)" <<<"$OUT" || fail "the release does not show --allow-outdated: $OUT"

step "token rotation"
OLD_TOKEN="$(grep -A1 "$REG" /root/.yarnrc.yml | sed -n 's/.*npmAuthToken: *//p' | tr -d '"')"
clowctl --context stand npm token rotate
NEW_TOKEN="$(grep -A1 "$REG" /root/.yarnrc.yml | sed -n 's/.*npmAuthToken: *//p' | tr -d '"')"
[ "$NEW_TOKEN" != "$OLD_TOKEN" ] || fail "rotation did not rewrite ~/.yarnrc.yml"
[ "$(code "$OLD_TOKEN" "$REG-/whoami")" = 200 ] || fail "the old token stopped before its grace ended"
[ "$(code "$NEW_TOKEN" "$REG-/whoami")" = 200 ] || fail "the new token is refused"
(cd "$W/app" && rm -rf node_modules && yarn cache clean --all >/dev/null && yarn install >/dev/null) || fail "yarn install with the rotated token"
clowctl --context stand npm token rotate --now
[ "$(code "$NEW_TOKEN" "$REG-/whoami")" = 401 ] || fail "--now did not stop the previous token"
TOKEN="$(grep -A1 "$REG" /root/.yarnrc.yml | sed -n 's/.*npmAuthToken: *//p' | tr -d '"')"

# the plugin step keeps its own home, clowctl config and Claude Code settings, so the npm login
# above (and ~/.yarnrc.yml) stays as it is
P="$W/plugins"
plug() { HOME="$P/home" CLOWDR_CONFIG="$P/clowctl-config" CLAUDE_CONFIG_DIR="$P/claude" "$@"; }
# plugin_served FILE: the marketplace as PLUGIN_AUTH sees it lists greeter, and its zip has the
# digest the marketplace names
plugin_served() {
	curl -fsS -H "Authorization: $PLUGIN_AUTH" "$API/plugins/marketplace.json" >"$1" || fail "marketplace.json"
	jq -e --arg u "$API/plugins/@stand/greeter/1.0.0.zip" \
		'.owner.name == "Stand" and (.plugins | length) == 1 and .plugins[0].name == "greeter" and .plugins[0].source.url == $u' \
		"$1" >/dev/null || fail "marketplace.json: $(cat "$1")"
	curl -fsS -H "Authorization: $PLUGIN_AUTH" -o "$P/greeter.zip" "$(jq -r '.plugins[0].source.url' "$1")" || fail "the plugin zip"
	[ "$(sha256sum <"$P/greeter.zip" | cut -d' ' -f1)" = "$(jq -r '.plugins[0].source.sha256' "$1")" ] ||
		fail "the zip's sha256 differs from marketplace.json"
	# no unzip on the stand host; python3 is there
	ENTRIES="$(python3 -c 'import sys, zipfile; print("\n".join(zipfile.ZipFile(sys.argv[1]).namelist()))' "$P/greeter.zip" 2>&1)" ||
		fail "the plugin zip does not open: $ENTRIES"
	grep -qx '.claude-plugin/plugin.json' <<<"$ENTRIES" || fail "plugin.json is not at the top of the zip: $ENTRIES"
}
if $NEW_HAS_PLUGINS; then
	step "a claude code plugin"
	mkdir -p "$P/home" "$P/claude" "$P/pkg/.claude-plugin" "$P/pkg/commands"
	plug clowctl context add stand "$API" --token "$ADMIN"
	plug clowctl --context stand npm login --name stand-plugins --scope plugins:read --scope 'npm:publish:@stand/*'
	cat >"$P/pkg/package.json" <<EOF
{"name": "@stand/greeter", "version": "1.0.0", "claude-plugin": true,
 "files": [".claude-plugin", "commands"], "publishConfig": {"registry": "$REG"}}
EOF
	echo '{"name": "greeter", "version": "1.0.0", "description": "Greets"}' >"$P/pkg/.claude-plugin/plugin.json"
	echo 'Say hello.' >"$P/pkg/commands/hello.md"
	(cd "$P/pkg" && plug clowctl --context stand npm publish) || fail "the plugin publish"
	OUT="$(plug clowctl --context stand plugins ls 2>&1)" || fail "clowctl plugins ls: $OUT"
	grep -q '^greeter@clowdr-127-0-0-1-sslip-io  *1\.0\.0' <<<"$OUT" || fail "clowctl plugins ls: $OUT"
	plug clowctl --context stand plugins setup
	SETTINGS="$P/claude/settings.json"
	MARKET="$(jq -r '.extraKnownMarketplaces | keys | join(" ")' "$SETTINGS")"
	[ "$MARKET" = clowdr-127-0-0-1-sslip-io ] || fail "settings.json: $(cat "$SETTINGS")"
	jq -e --arg u "$API/plugins/marketplace.json" '.extraKnownMarketplaces["clowdr-127-0-0-1-sslip-io"] |
		.autoUpdate == true and .source.source == "url" and .source.url == $u' "$SETTINGS" >/dev/null ||
		fail "settings.json: $(cat "$SETTINGS")"
	# clowctl is a link to clowdrd: the helper must run the link, or it would start a server
	HELPER="$(jq -r '.extraKnownMarketplaces["clowdr-127-0-0-1-sslip-io"].source.headersHelper' "$SETTINGS")"
	case "$HELPER" in "/usr/local/bin/clowctl plugins headers "*) ;; *) fail "the headers helper is $HELPER" ;; esac
	PLUGIN_AUTH="$(cd / && plug sh -c "$HELPER" | jq -r .Authorization)"
	plugin_served "$P/marketplace.json"
fi

step "roll back to $OLD"
if $NEW_HAS_PLUGINS; then plugins_block off; fi
if ! $OLD_HAS_NPM; then npm_block off; fi
install_and_wait "${OLD#v}" --version "$OLD"
served v5 || fail "v5 is not served after the rollback"
[ "$(cc releases web -o json | jq length)" -ge 5 ] || fail "releases lost in the rollback"
if $OLD_HAS_NPM; then
	# clowctl is $OLD's now, and from 0.4 on it checks the deprecated version locked above
	release v6 --allow-outdated
else
	release v6
fi
if $OLD_HAS_NPM; then
	# $OLD serves what it held before the upgrade: what the plugin got since is the plugin's
	legacy_served
	if $NEW_HAS_PLUGINS; then
		[ "$(code "${PLUGIN_AUTH#Bearer }" "$API/plugins/marketplace.json")" != 200 ] || fail "$OLD serves plugins"
	fi
else
	[ "$(code "$TOKEN" "$REG-/whoami")" != 200 ] || fail "$OLD serves npm"
fi
if $OLD_HAS_ANALYTICS; then
	analytics_seen stand_before || fail "$OLD lost its analytics in the rollback"
fi

step "upgrade again"
upgrade
nginx_follows_main_conf
served v6 || fail "v6 is not served after the second upgrade"
[ "$(code "$TOKEN" "$REG-/whoami")" = 200 ] || fail "the npm token did not survive the rollback"
legacy_served
if [ -z "$NEW" ]; then
	within 60 analytics_seen stand_after || fail "the analytics plugin lost its records in the rollback"
	analytics_seen stand_before || ! $OLD_HAS_ANALYTICS || fail "the analytics plugin lost what moved into it"
fi
# $OLD rewrote the history with its v6 deploy: its own fields only, so the v5 mark is gone.
[ "$(cc releases web -o json | jq length)" -ge 6 ] || fail "releases lost in the second upgrade"
(cd "$W/app" && rm -rf node_modules && yarn cache clean --all >/dev/null && yarn install >/dev/null) || fail "yarn install after the second upgrade"
if $NEW_HAS_PLUGINS; then
	# what $OLD stored, or rewrote without the plugin fields it does not know, is a plugin again
	plugin_served "$P/marketplace-again.json"
fi
release v7 --allow-outdated

# A server plugin, built from examples/plugin-hello: a private image pushed to the server's
# registry, run read-only as nobody with no network; its public route on the deploy host, its
# project route with the project's token, a route on the site's own domain, and its data
# surviving an upgrade of the plugin.
if [ -z "$NEW" ]; then
	step "a server plugin"
	hello_up() { [ "$(curl -fsS "$API/x/hello/hello" 2>/dev/null)" = "hello  at $API/x/hello" ]; }
	mkdir -p "$W/hello/data"
	touch "$W/hello/data/.keep"
	(cd "$SRC" && CGO_ENABLED=0 go build -buildvcs=false -trimpath -o "$W/hello/hello" ./examples/plugin-hello)
	printf 'FROM scratch\nCOPY hello /hello\nCOPY --chown=65534:65534 data /data\nUSER 65534:65534\nENTRYPOINT ["/hello"]\n' >"$W/hello/Dockerfile"
	docker build -q -t stand-hello-plugin "$W/hello" >/dev/null
	if out="$(admin plugin install hello --push stand-hello-plugin --grant http:public,http:project --memory 16m 2>&1)"; then
		fail "a plugin got a capability that was not granted"
	fi
	grep -q "events:projects, notify:send, which were not granted" <<<"$out" || fail "refused for another reason: $out"
	admin plugin install hello --push stand-hello-plugin --grant http:public,http:project,events:projects,notify:send --memory 16m
	admin plugin ls | grep -q '^hello .*running' || fail "the plugin is not running: $(admin plugin ls)"
	[ "$(docker inspect -f '{{.HostConfig.NetworkMode}} {{.HostConfig.ReadonlyRootfs}} {{.Config.User}}' clowdr-plugin-hello)" = "none true 65534:65534" ] ||
		fail "the plugin's container is not locked down"
	hello_up || fail "public route: $(curl -sS "$API/x/hello/hello")"
	curl -fsS -X POST --data "kept" -H "Authorization: Bearer $PROJECT_TOKEN" "$API/v1/projects/shop/x/hello/notes" || fail "project route"
	[ "$(code "" "$API/v1/projects/shop/x/hello/notes")" = 401 ] || fail "the project route takes no token"
	[ "$(code "$ADMIN" "$API/_plugin/shop/hello/hello")" = 404 ] || fail "/_plugin/ answers on the deploy host"
	cd "$W/shop"
	sed -i "s|^    memory: 32m|    memory: 32m\n    routes:\n      - { path: /_hello/, plugin: hello }|" deploy.yml
	release v8 --allow-outdated
	[ "$(site _hello/hello)" = "hello shop at https://$SITE/_hello" ] || fail "route on the site: $(site _hello/hello)"
	served v8 || fail "the site lost its root to the plugin route"
	admin plugin install hello --push stand-hello-plugin --grant http:public,http:project,events:projects,notify:send --memory 24m
	[ "$(curl -fsS -H "Authorization: Bearer $PROJECT_TOKEN" "$API/v1/projects/shop/x/hello/notes")" = kept ] || fail "the plugin's data did not survive its upgrade"
	systemctl restart clowdrd
	within 60 hello_up || fail "the plugin is not back after clowdrd restarts"
	admin plugin rm hello --purge <<<y
	[ "$(code "" "$API/x/hello/hello")" = 404 ] || fail "a removed plugin still answers"
	docker volume inspect clowdr-plugin-hello >/dev/null 2>&1 && fail "--purge kept the data volume"
fi

# The official telegram plugin, its image built by clowdrd: installed
# by clowdrd itself for platform.yml notify.telegram (the setting from before the plugin), then by
# hand against a stand-in for the Bot API, where a deploy's alert has to arrive, and the
# notification another plugin sends through the host API.
if [ -z "$NEW" ]; then
	step "the telegram plugin delivers alerts and notifications"
	cd "$W/shop"
	sed -i '/^    routes:$/d; /_hello\//d' deploy.yml # its plugin is gone
	printf 'notify:\n  telegram: { token: "123:stand", chat_id: "42" }\ninstall:\n  ghost: { image: clowdr.local/none/ghost:1, memory: 8m }\n' >>/etc/clowdr/platform.yml
	systemctl restart clowdrd
	telegram_running() { admin plugin ls | grep -q '^telegram .*running'; }
	within 90 telegram_running || fail "notify.telegram did not install the telegram plugin: $(admin plugin ls)"
	admin platform status | grep -q "delivered by telegram" || fail "status: $(admin platform status | tail -3)"
	admin platform status | grep -q "plugin ghost is in platform.yml but not installed" || fail "no warning about a plugin that did not install: $(admin platform status | tail -3)"
	sed -i '/^notify:$/,$d' /etc/clowdr/platform.yml
	systemctl restart clowdrd # platform.yml is read at start
	within 60 is_version stand-dev || fail "clowdrd is not back"
	gw="$(docker network inspect bridge -f '{{(index .IPAM.Config 0).Gateway}}')"
	rm -f "$W/telegram.log"
	node -e '
		require("http").createServer((req, res) => {
			let b = ""; req.on("data", (c) => (b += c)); req.on("end", () => {
				const f = new URLSearchParams(b);
				require("fs").appendFileSync(process.argv[1], `${req.url} ${f.get("chat_id")} ${f.get("text")}\n`);
				res.end("{\"ok\":true}");
			});
		}).listen(11599, "0.0.0.0");' "$W/telegram.log" &
	TG_PID=$!
	admin plugin install telegram --env TELEGRAM_TOKEN=123:stand --env TELEGRAM_CHAT_ID=42 --env "TELEGRAM_API=http://$gw:11599"
	admin plugin ls | grep -q '^telegram .*notify:deliver,net:egress' || fail "the official plugin did not get what its manifest asks for: $(admin plugin ls)"
	release v9 --allow-outdated
	tg_got() { grep -q "^/bot123:stand/sendMessage 42 $1" "$W/telegram.log"; }
	within 30 tg_got '✅ shop/web' || fail "no deploy alert reached Telegram: $(cat "$W/telegram.log" 2>/dev/null)"
	# another plugin's note goes through the host API to telegram
	admin plugin install hello --push stand-hello-plugin --grant http:public,http:project,events:projects,notify:send --memory 16m
	curl -fsS -X POST --data "sent" -H "Authorization: Bearer $PROJECT_TOKEN" "$API/v1/projects/shop/x/hello/notes" || fail "project route"
	within 30 tg_got '📣 shop: a new note' || fail "the plugin's notification did not reach Telegram: $(cat "$W/telegram.log" 2>/dev/null)"
	kill "$TG_PID"
	admin plugin rm hello --purge <<<y
	admin plugin rm telegram --purge <<<y
	admin platform status | grep -q "none are delivered" || fail "status after the removal: $(admin platform status | tail -3)"
fi

# The official indexnow plugin on its deploy hooks: deploy.yml's indexnow block (the older form
# of plugins.indexnow) makes the plugin serve the key file on the site and, once the release is
# live, read the sitemap through the server's nginx and submit it to a stand-in for IndexNow;
# clowctl indexnow runs in the plugin. Without the plugin, a deploy with the block is refused.
if [ -z "$NEW" ]; then
	step "the indexnow plugin submits the sitemap after a deploy"
	gw="$(docker network inspect bridge -f '{{(index .IPAM.Config 0).Gateway}}')"
	rm -f "$W/indexnow.log"
	node -e '
		require("http").createServer((req, res) => {
			let b = ""; req.on("data", (c) => (b += c)); req.on("end", () => {
				require("fs").appendFileSync(process.argv[1], `${req.url} ${b}\n`);
				res.statusCode = 202; res.end();
			});
		}).listen(11598, "0.0.0.0");' "$W/indexnow.log" &
	IN_PID=$!
	admin plugin install indexnow --env "INDEXNOW_ENDPOINT=http://$gw:11598/indexnow"
	admin plugin ls | grep -q '^indexnow .*hooks:deploy' || fail "the indexnow plugin did not get its hooks: $(admin plugin ls)"
	cd "$W/shop"
	printf '<?xml version="1.0" encoding="UTF-8"?>\n<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9"><url><loc>https://%s/</loc></url><url><loc>https://%s/a</loc></url></urlset>\n' "$SITE" "$SITE" >web/public/sitemap.xml
	sed -i "s|^    memory: 32m|    memory: 32m\n    indexnow: { key: stand-key-0123 }|" deploy.yml
	release v10 --allow-outdated 2>&1 | tee "$W/indexnow-deploy.log"
	grep -q 'indexnow: ✓ web: IndexNow accepted 2 URLs (202)' "$W/indexnow-deploy.log" || fail "no submission in the deploy's output"
	[ "$(site stand-key-0123.txt)" = stand-key-0123 ] || fail "the key file is not served on the site: $(site stand-key-0123.txt 2>&1)"
	grep -q "\"keyLocation\":\"https://$SITE/stand-key-0123.txt\"" "$W/indexnow.log" || fail "IndexNow got: $(cat "$W/indexnow.log")"
	cc indexnow web /a || fail "clowctl indexnow"
	[ "$(grep -c '^/indexnow ' "$W/indexnow.log")" = 2 ] || fail "clowctl indexnow submitted nothing: $(cat "$W/indexnow.log")"
	kill "$IN_PID"
	admin plugin rm indexnow --purge <<<y
	if out="$(cc deploy web --tag v11 --allow-outdated 2>&1)"; then
		fail "a deploy with an indexnow block went through without the plugin"
	fi
	grep -q "plugin indexnow does not run on this server" <<<"$out" || fail "refused for another reason: $out"
	sed -i '/indexnow: { key: stand-key-0123 }/d' deploy.yml
fi

step "stand scenario passed"
