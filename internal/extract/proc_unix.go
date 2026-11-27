//go:build unix

package extract

import (
	"os/exec"
	"syscall"
)

// detach runs cmd in its own process group, so a Ctrl-C at the terminal reaches concord,
// which cancels the tool itself, rather than killing the tool mid-file. Cancelling kills
// the whole group, including any children the tool started.
func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
}
