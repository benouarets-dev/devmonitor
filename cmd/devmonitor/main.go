// Command devmonitor streams the activity of coding-agent sessions into the opngw dashboard
// and relays messages between sessions, on this and other machines.
package main

import (
	"fmt"
	"os"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: devmonitor <command> [args]")
		return 2
	}
	fmt.Fprintf(os.Stderr, "devmonitor: unknown command %q\n", args[0])
	return 2
}
