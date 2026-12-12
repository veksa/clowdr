//go:build !linux

package plugin

import (
	"context"
	"net"
)

// dialSocket connects to the unix socket at path. Plugins run only on Linux; elsewhere (tests,
// a developer's machine) it dials as is.
func dialSocket(ctx context.Context, path string) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, "unix", path)
}
