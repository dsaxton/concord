//go:build !unix

package extract

import "os/exec"

func detach(*exec.Cmd) {}
