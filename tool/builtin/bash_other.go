//go:build !unix

package builtin

import "os/exec"

func configureCmdProcessGroup(_ *exec.Cmd) {}

func killProcessGroup(_ *exec.Cmd) error { return nil }
