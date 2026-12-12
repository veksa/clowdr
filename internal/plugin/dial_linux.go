package plugin

import (
	"context"
	"fmt"
	"net"
	"syscall"
)

// dialSocket connects to the unix socket at path, which a plugin created, without following a
// link it may have put there instead (to another socket of the host): it opens the file itself,
// checks it is a socket and connects through /proc/self/fd.
func dialSocket(ctx context.Context, path string) (net.Conn, error) {
	fd, err := syscall.Open(path, syscall.O_PATH|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("dial %s: %w", path, err)
	}
	defer syscall.Close(fd)
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return nil, fmt.Errorf("dial %s: %w", path, err)
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFSOCK {
		return nil, fmt.Errorf("dial %s: not a socket", path)
	}
	return (&net.Dialer{}).DialContext(ctx, "unix", fmt.Sprintf("/proc/self/fd/%d", fd))
}
