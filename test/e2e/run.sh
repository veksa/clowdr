#!/usr/bin/env bash
# End-to-end test on a real Linux host (a GitHub Actions ubuntu runner or a throwaway VM; it
# installs clowdrd system-wide and takes ports 80, 443 and 7443):
#   Docker 29 with the containerd image store → install.sh with a local build → a project's
#   whole life cycle through clowctl, with traffic going through nginx.
#
#   sudo test/e2e/run.sh                          (builds with go)
#   sudo CLOWDR_BINARY=./clowdrd test/e2e/run.sh  (a prebuilt linux binary)
set -euo pipefail
# shellcheck source=lib.sh
. "$(dirname "$0")/lib.sh"

setup
if clowctl --context e2e project create other --domains other.example.com 2>/dev/null; then
	fail "a project token created a project"
fi

step "first deploy"
release v1
slow_nginx_dns
[ "$(get release.txt)" = v1 ] || fail "v1 is not served"
cc ps
cc routes
has "$DOMAIN" cc routes || fail "routes do not list $DOMAIN"

step "deploy under load: no failed requests"
load_start
release v2
load_stop "deploy v2"
[ "$(get release.txt)" = v2 ] || fail "v2 is not served"
[ "$(cc releases web -o json | jq length)" -ge 2 ] || fail "releases: expected 2"

step "a release that never becomes healthy keeps the old one serving"
rm web/public/health
load_start
if cc deploy web --tag v3-broken; then
	fail "an unhealthy release was switched to"
fi
load_stop "failed deploy v3"
[ "$(get release.txt)" = v2 ] || fail "v2 is not served after the failed deploy"
echo ok >web/public/health
has v3-broken cc releases web || fail "the failed release is not in the history"

step "rollback under load"
load_start
cc rollback web
load_stop "rollback"
[ "$(get release.txt)" = v1 ] || fail "rollback did not bring back v1"

step "exec"
[ "$(cc exec web -- cat /www/release.txt)" = v1 ] || fail "exec: wrong release in the container"

step "scale"
load_start
cc scale web=2
load_stop "scale to 2"
[ "$(cc status web -o json | jq '.containers | length')" -eq 2 ] || fail "expected 2 containers"
for _ in $(seq 10); do get release.txt >/dev/null; done
load_start
cc scale web=1
load_stop "scale to 1"

step "restart under load"
load_start
cc restart web
load_stop "restart"

step "clowdrd restart does not touch traffic"
load_start
systemctl restart clowdrd
eventually clowctl --context e2e version
load_stop "clowdrd restart"
[ "$(get release.txt)" = v1 ] || fail "v1 is not served after clowdrd restart"

step "logs, access log and events"
get release.txt >/dev/null
eventually has "response:200" cc logs web --since 10m # busybox httpd -v
eventually has /release.txt cc access "$DOMAIN" --since 10m
eventually has deploy cc events
cc top --once

step "stop and start"
cc stop web
eventually not_served || fail "a stopped service still answers"
cc start web
eventually get release.txt
[ "$(get release.txt)" = v1 ] || fail "v1 is not served after start"

step "diff and gc"
cc diff || true
CLOWDR_TOKEN= clowctl --context e2e gc

step "rename the project under load: no failed requests"
served="$(get release.txt)"
load_start
CLOWDR_TOKEN= clowctl --context e2e project rename shop store --yes
load_stop "rename"
[ "$(get release.txt)" = "$served" ] || fail "$served is not served after the rename"
eventually no_containers || fail "containers of the old name left after the rename"
sed -i 's/^project: shop/project: store/' deploy.yml
has web cc ps || fail "the project token does not see the service under the new name"
[ "$(cc releases web -o json | jq length)" -ge 2 ] || fail "release history lost in the rename"
cc logs web --tail 1 >/dev/null || fail "no logs under the new name"
release v-renamed
[ "$(get release.txt)" = v-renamed ] || fail "a deploy under the new name is not served"
eventually env CLOWDR_TOKEN= clowctl --context e2e project rename store shop --yes || fail "rename back"
eventually no_store_containers || fail "containers of the new name left after renaming back"
sed -i 's/^project: store/project: shop/' deploy.yml

step "sleep after a minute without a request, wake on the next one"
none_running() { [ -z "$(docker ps -q --filter label=clowdr.project=shop --filter label=clowdr.role=service)" ]; }
echo '    sleep_after: 1m' >>deploy.yml
release v-sleep
[ "$(get release.txt)" = v-sleep ] || fail "v-sleep is not served"
systemctl stop clowdrd # its requests go through clowdrd
curl -s -D "$WORK/down" -o /dev/null --max-time 5 -H "Host: $DOMAIN" http://127.0.0.1/release.txt
grep -q " 503 " "$WORK/down" && grep -qi "^retry-after:" "$WORK/down" || fail "no 503 with Retry-After while clowdrd is down"
systemctl start clowdrd
eventually clowctl --context e2e version
eventually get release.txt
within 150 has sleeping cc ps || fail "the service did not fall asleep"
within 30 none_running || fail "a sleeping service has a running container"
has sleeping cc status web || fail "status does not say it sleeps"
systemctl restart clowdrd
eventually clowctl --context e2e version
sleep 3
none_running || fail "a clowdrd restart woke the service"
wakers=()
for i in $(seq 20); do
	curl -fsS --max-time 40 -H "Host: $DOMAIN" http://127.0.0.1/release.txt >"$WORK/wake.$i" &
	wakers+=($!)
done
for pid in "${wakers[@]}"; do wait "$pid" || fail "a request to a sleeping service failed"; done
for i in $(seq 20); do
	[ "$(cat "$WORK/wake.$i")" = v-sleep ] || fail "a request to a sleeping service got: $(cat "$WORK/wake.$i")"
done
eventually has woke cc events
if docker logs --since 1m clowdr-nginx 2>&1 | grep "could not be resolved"; then
	fail "nginx looks up the containers of a sleeping service"
fi
[ "$(cc events | grep -c woke)" -eq 1 ] || fail "20 requests at once woke the service more than once"

step "remove the service"
cc rm web --yes
eventually not_served || fail "a removed service still answers"
eventually no_containers || fail "containers left after rm"

step "e2e passed"
