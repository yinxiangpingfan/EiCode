//go:build unix

package hook

import (
	"os"
	"os/exec"
	"syscall"
)

// configureCancel 超时或取消时终止整个进程组(与 bash 工具同一做法)。
func configureCancel(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if err == syscall.ESRCH {
			return os.ErrProcessDone
		}
		return err
	}
}
