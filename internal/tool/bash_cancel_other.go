//go:build !unix

package tool

import "os/exec"

func configureBashCancellation(*exec.Cmd) {}
