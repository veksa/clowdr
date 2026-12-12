//go:build unix

package plugin

import (
	"os"
	"os/exec"
	"syscall"
)

// setOfficialCred makes cmd run as the official plugins' user (clowdrd is root, the plugin is
// not). Only clowdrd, which runs on Linux, reaches this.
func setOfficialCred(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: OfficialUser, Gid: OfficialUser}}
}

// nlink is the number of hard links to the file fi, or 1 where the system does not say.
func nlink(fi os.FileInfo) uint64 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Nlink)
	}
	return 1
}
