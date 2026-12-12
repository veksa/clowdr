#!/bin/sh
# Builds the official plugins for this machine's linux architecture into DIR, named as a release
# names them (clowdr-plugin-<name>_linux_<arch>), for install.sh --plugins with a local build.
#   test/e2e/build-plugins.sh DIR [VERSION]
set -eu
dir=${1:?dir} version=${2:-e2e}
root="$(cd "$(dirname "$0")/../.." && pwd)"
arch="$(cd "$root" && go env GOARCH)"
mkdir -p "$dir"
for p in "$root"/plugins/*/; do
	name="$(basename "$p")"
	(cd "$root" && CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags "-s -w -X main.version=$version" \
		-o "$dir/clowdr-plugin-${name}_linux_$arch" "./plugins/$name")
done
