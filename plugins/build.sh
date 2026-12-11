#!/bin/sh
# Builds the image of an official plugin (plugins/<name>): the static binary alone, running as
# nobody. The release pushes them as ghcr.io/veksa/clowdr-<name>:v<version>; clowdrd installs and
# upgrades them by that name (internal/plugin/official.go).
#
#   plugins/build.sh NAME VERSION                  this machine's architecture, loaded into docker
#   plugins/build.sh NAME VERSION --push           linux/amd64 and linux/arm64, pushed
#
# VERSION is clowdrd's (0.10.0, or stand-dev for a working tree): the tag is v0.10.0 or stand-dev.
set -eu
root="$(cd "$(dirname "$0")/.." && pwd)"
name=${1:?name} version=${2:?version} push=${3:-}
[ -d "$root/plugins/$name" ] || { echo "no plugins/$name" >&2; exit 2; }
case "$version" in
[0-9]*.[0-9]*.[0-9]*) tag="v$version" ;;
*) tag="$version" ;;
esac
image="${CLOWDR_OFFICIAL_REPO:-ghcr.io/veksa/clowdr-}$name:$tag"
work="$(mktemp -d)"
trap 'rm -r "$work"' EXIT
if [ "$push" = --push ]; then archs="amd64 arm64"; else archs="$(go env GOARCH)"; fi
for arch in $archs; do
	(cd "$root" && CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath -ldflags "-s -w -X main.version=$version" -o "$work/plugin-$arch" "./plugins/$name")
done
# what the plugin asks for, in the image's label: clowdrd grants an official plugin what it asks
manifest="$(cd "$root" && go run -ldflags "-X main.version=$version" "./plugins/$name" manifest)"
mkdir "$work/data"
cat >"$work/Dockerfile" <<'DOCKERFILE'
FROM scratch
ARG TARGETARCH
COPY plugin-${TARGETARCH} /plugin
COPY --chown=65534:65534 data /data
USER 65534:65534
ENTRYPOINT ["/plugin"]
DOCKERFILE
label="org.opencontainers.image.source=https://github.com/veksa/clowdr"
if [ "$push" = --push ]; then
	docker buildx build --platform linux/amd64,linux/arm64 --label "$label" --label "io.clowdr.plugin.manifest=$manifest" -t "$image" --push "$work"
else
	docker build -q --platform "linux/$archs" --label "$label" --label "io.clowdr.plugin.manifest=$manifest" -t "$image" "$work" >/dev/null
fi
echo "$image"
