//go:build windows

package main

import (
	"os/exec"
	"strings"
	"syscall"
)

// launchServer starts cs2.exe through "cmd /c start", exactly like the old .bat.
// Starting it directly from Go would hand it redirected (empty) output
// handles, which leaves the server's console window blank.
func launchServer(exe, dir string, args []string) error {
	quoted := make([]string, len(args))
	for i, a := range args {
		if a == "" || strings.ContainsAny(a, " \t\"") {
			a = `"` + strings.ReplaceAll(a, `"`, ``) + `"`
		}
		quoted[i] = a
	}
	line := `cmd /c start "CS2 server" /D "` + dir + `" "` + exe + `" ` + strings.Join(quoted, " ")
	cmd := exec.Command("cmd")
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: line, HideWindow: true}
	return cmd.Run()
}

func openBrowser(url string) {
	exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
}
