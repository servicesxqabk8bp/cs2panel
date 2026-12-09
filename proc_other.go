//go:build !windows

package main

import "os/exec"

func launchServer(exe, dir string, args []string) error {
	cmd := exec.Command(exe, args...)
	cmd.Dir = dir
	return cmd.Start()
}

func openBrowser(url string) {
	exec.Command("xdg-open", url).Start()
}
