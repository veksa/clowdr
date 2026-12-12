//go:build !unix

package plugin

import (
	"os"
	"os/exec"
)

// The plugin host runs only on Linux; these let clowctl (which reaches none of this) build on
// other systems. setOfficialCred does nothing, and nothing is taken for a shared hard link.
func setOfficialCred(*exec.Cmd) {}

func nlink(os.FileInfo) uint64 { return 1 }
