package plugin

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// The folders of the plugins on the host:
//
//	<run>/              root's only: no local user reaches a plugin's sockets
//	<run>/<name>/       root's, mounted read-only at /run/clowdr: host.sock, which clowdrd serves
//	<run>/<name>/sock/  anyone's (the plugin runs as whatever user its image says), mounted at
//	                    /run/clowdr/sock: plugin.sock, which the plugin serves
//
// A plugin writes only to sock/, so it cannot put a link where clowdrd creates or changes a file,
// and clowdrd connects to plugin.sock without following a link (dialSocket).

const sockDirName = "sock"

// labelLayout marks a plugin container made with these folders; one without it is made again.
const (
	labelLayout = "clowdr.plugin.layout"
	layout      = "2"
)

// pluginDirs makes the folders of plugin name, and returns its own and the one it writes to.
func (h *Host) pluginDirs(name string) (dir, sock string, err error) {
	if err = realDir(h.runDir(), 0o700); err != nil {
		return
	}
	dir = filepath.Join(h.runDir(), name)
	if err = realDir(dir, 0o755); err != nil {
		return
	}
	sock = filepath.Join(dir, sockDirName)
	err = realDir(sock, 0o777)
	return
}

// realDir makes path a folder with mode, replacing a link or a file a plugin left there (a
// container of an older clowdrd could write to its whole folder). Its parent is root's, so what
// it checks stays true.
func realDir(path string, mode fs.FileMode) error {
	fi, err := os.Lstat(path)
	if err == nil && !fi.IsDir() {
		if err := os.Remove(path); err != nil {
			return err
		}
		err = fs.ErrNotExist
	}
	if errors.Is(err, fs.ErrNotExist) {
		if err := os.Mkdir(path, mode); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
	} else if err != nil {
		return err
	}
	return os.Chmod(path, mode)
}
