//go:build !windows

package main

import (
	"errors"
	"os/exec"
	"runtime"
	"syscall"
	"time"
)

func configureBackgroundProcess(*exec.Cmd) {}

func configureGUIProcess(*exec.Cmd) {}

// showFatalMessage puts a message in front of the user when there is no window
// to show it in. A .app launched from Finder has no terminal attached, so
// println() output goes nowhere and a startup failure looks like the app simply
// not launching. osascript is macOS's own scripting interface, so this needs no
// new dependency; Linux is not a product platform and gets nothing.
//
// Errors are deliberately ignored: every caller is already on a failure path,
// so a dialog that cannot open must not become the error being reported.
func showFatalMessage(title, message string) {
	if runtime.GOOS != "darwin" {
		return
	}
	script := "display dialog " + appleScriptLiteral(message) +
		" with title " + appleScriptLiteral(title) +
		` buttons {"好"} default button 1 with icon stop`
	_ = exec.Command("osascript", "-e", script).Run()
}

// waitForProcess polls until pid exits (up to relaunchWaitTimeout). On Unix,
// os.Process.Wait only works for direct child processes (returning ECHILD for a
// parent PID), so signal 0 is used to check liveness.
func waitForProcess(pid int) {
	deadline := time.Now().Add(relaunchWaitTimeout)
	for time.Now().Before(deadline) {
		err := syscall.Kill(pid, 0)
		if err != nil && !errors.Is(err, syscall.EPERM) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}
