//go:build windows

package jobengine

import "os/exec"

// setProcessGroup is a no-op on Windows. Production runs on Linux; Windows
// builds exist for development only and use the default process kill.
func setProcessGroup(cmd *exec.Cmd) {}
