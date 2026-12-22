// Command qits-system-runner is the target runner: one static binary in the
// qits/qits-system-runner image, run by the install script with the node's
// docker socket, its state volume at /var/lib/qits-system-runner and its
// settings in QITS_SYSTEM_RUNNER_*. `qits-system-runner health` answers the
// heartbeat check; QITS_SYSTEM_RUNNER_PRINT_VERSION=1 prints the version.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/buildinfo"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/launcher"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := launcher.Main(ctx, os.Args[1:], os.LookupEnv, os.Stdout, buildinfo.Version)
	stop()
	os.Exit(code)
}
