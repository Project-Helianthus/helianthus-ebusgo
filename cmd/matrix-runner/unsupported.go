//go:build tinygo

// Command matrix-runner starts processes and opens sockets, so it needs a host
// system. A TinyGo build refuses to run.
package main

import "os"

func main() {
	_, _ = os.Stderr.WriteString("matrix-runner: needs a host system; refusing to run\n")
	os.Exit(2)
}
