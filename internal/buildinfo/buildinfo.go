// Package buildinfo carries the version the release stamps into the binary.
//
// The Dockerfile sets it with
// -ldflags "-X qits.wohlben.eu/qits-system-runner-godaemon/internal/buildinfo.Version=<tag>".
// It is what QITS_SYSTEM_RUNNER_PRINT_VERSION=1 prints, what the Hello's
// runnerVersion says, and the <version> in the runner container's name
// (qits-system-runner-<id8>-<version>). Java: SystemRunnerBinary.VERSION.
package buildinfo

// Version is the released tag, "dev" in a developer's build.
var Version = "dev"
