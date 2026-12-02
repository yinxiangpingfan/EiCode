//go:build !unix

package hook

import "os/exec"

func configureCancel(*exec.Cmd) {}
