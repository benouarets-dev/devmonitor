package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
)

// cmdSpawn is the macOS engine app's launcher: spawn <program> [args...] starts program as
// a child (not exec), forwards SIGTERM/SIGINT/SIGHUP and exits with its status. The app
// thereby stays the responsible process for Local Network privacy. Keep this interface
// stable: the app holds an old copy of the binary and only ever calls this command.
func cmdSpawn(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: devmonitor spawn <program> [args...]")
		return 64
	}
	c := exec.Command(args[0], args[1:]...)
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	if err := c.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "devmonitor spawn: cannot start %s: %v\n", args[0], err)
		return 71
	}
	go func() {
		for s := range sigs {
			c.Process.Signal(s)
		}
	}()
	err := c.Wait()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if ws, ok := exit.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal())
		}
		return exit.ExitCode()
	}
	if err != nil {
		return 70
	}
	return 0
}
