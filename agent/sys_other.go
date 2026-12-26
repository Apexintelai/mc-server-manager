//go:build !windows

package main

import (
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
)

func hideWindow(*exec.Cmd) {}
func openURL(u string)     { fmt.Println("OPEN", u) }
func memory() (int, int) {
	var i syscall.Sysinfo_t
	syscall.Sysinfo(&i)
	return int(i.Totalram >> 20), int(i.Totalram >> 20)
}
func diskFree(p string) uint64 {
	var s syscall.Statfs_t
	syscall.Statfs(p, &s)
	return s.Bavail * uint64(s.Bsize)
}
func keepAwake(bool) {}
func runUI(a *Agent) {
	a.status = func(s string) { fmt.Println("STATUS", s) }
	c := make(chan os.Signal, 1)
	signal.Notify(c, os.Interrupt, syscall.SIGTERM)
	go a.run()
	<-c
	a.shutdown()
}
