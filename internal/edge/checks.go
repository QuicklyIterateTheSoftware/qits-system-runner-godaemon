package edge

import (
	"context"
	"os"
	"strings"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// The edge area's health checks, with the Java's names, data and wording
// (TargetHealthChecks.network and .resolvers):
//
//   - network: the build network exists; data {network, presence, driver,
//     builder}. Missing is ok while no builder was ever created, and fails
//     once one exists: a builder whose network went is one no image build
//     lease can reach. Read-only.
//   - resolvers (qits-2090): never probes anything; data {own}, the
//     nameserver addresses of the runner's own resolv.conf, in order. Always
//     ok; an unreadable file answers an empty list.

const (
	// BuildNetworkPurpose and BuilderPurpose name the build plane's network
	// and builder (BuildPlane.NETWORK, BuildPlane.BUILDER).
	BuildNetworkPurpose = "build"
	BuilderPurpose      = "buildkitd"
	// StampLabelSuffix is the builder's stamp label below the runner's
	// namespace (BuildPlane.STAMP_LABEL_SUFFIX).
	StampLabelSuffix = "buildkitd"
)

// Presence is how docker sees one of the build plane's objects. Java: BuildPlane.Presence.
type Presence string

const (
	Absent  Presence = "ABSENT"
	Present Presence = "PRESENT"
	Foreign Presence = "FOREIGN"
	Unknown Presence = "UNKNOWN"
)

// absent reports whether a failed read-only look said "no such object",
// never a timeout. Java: BuildPlane.absent.
func absent(r runner.DockerResult) bool {
	d := strings.ToLower(r.Detail())
	return !r.TimedOut && (strings.Contains(d, "no such object") || strings.Contains(d, "no such container") ||
		strings.Contains(d, "no such network") || strings.Contains(d, "not found"))
}

// buildNetwork is the build network as docker sees it now. Java: BuildPlane.network.
func buildNetwork(ctx context.Context, d *runner.Docker, name string) (Presence, string, string) {
	r := d.Run(ctx, d.Argv.SwarmNetworkInspect(name, "{{.Driver}}"))
	if !r.OK() {
		if absent(r) {
			return Absent, "", ""
		}
		return Unknown, "", r.Detail()
	}
	return Present, strings.TrimSpace(r.Stdout), ""
}

// builderPresence is the builder as docker sees it now. Java: BuildPlane.builder.
func builderPresence(ctx context.Context, d *runner.Docker, name string) Presence {
	argv, err := d.Argv.InspectTypeContainerFormat(name,
		`{{index .Config.Labels "`+identity.DriverNamespace()+StampLabelSuffix+`"}}|{{.State.Status}}`)
	if err != nil {
		return Unknown
	}
	r := d.Run(ctx, argv)
	if !r.OK() {
		if absent(r) {
			return Absent
		}
		return Unknown
	}
	line := strings.TrimSpace(r.Stdout)
	if line == "" {
		return Absent
	}
	stamp, _, _ := strings.Cut(line, "|")
	if stamp == "" || stamp == "<no value>" {
		return Foreign
	}
	return Present
}

// NetworkCheck is the "network" check for runnerID's build plane.
func NetworkCheck(d *runner.Docker, runnerID string) runner.HealthCheck {
	name := identity.MustNodeName(runnerID, BuildNetworkPurpose)
	builder := identity.MustNodeName(runnerID, BuilderPurpose)
	return runner.HealthCheckFunc{CheckName: "network", Fn: func(ctx context.Context) runner.CheckResult {
		presence, driver, detail := buildNetwork(ctx, d, name)
		data := map[string]any{"network": name, "presence": string(presence), "driver": nil, "builder": nil}
		if driver != "" {
			data["driver"] = driver
		}
		switch presence {
		case Present:
			return runner.CheckResult{OK: true, Detail: name + " exists (" + orNull(driver) + ")", Data: data}
		case Unknown:
			return runner.CheckResult{OK: false, Detail: "docker did not answer an inspect of " + name + ": " + detail, Data: data}
		}
		b := builderPresence(ctx, d, builder)
		data["builder"] = string(b)
		if b == Absent {
			return runner.CheckResult{OK: true, Detail: "not needed yet: " + name + " is created with the builder", Data: data}
		}
		return runner.CheckResult{OK: false, Detail: name + " is missing while " + builder + " is " +
			strings.ToLower(string(b)) + "; the next image build lease recreates it", Data: data}
	}}
}

func orNull(s string) string {
	if s == "" {
		return "null"
	}
	return s
}

// ResolversCheck is the "resolvers" check over resolvConf.
func ResolversCheck(resolvConf string) runner.HealthCheck {
	return runner.HealthCheckFunc{CheckName: "resolvers", Fn: func(context.Context) runner.CheckResult {
		own := OwnResolvers(resolvConf)
		list := make([]any, len(own))
		for i, s := range own {
			list[i] = s
		}
		return runner.CheckResult{OK: true, Detail: "this runner resolves through " + javaList(own),
			Data: map[string]any{"own": list}}
	}}
}

// OwnResolvers is the "nameserver <addr>" lines of resolvConf, verbatim and in
// order: no ExtServers comment, loopback and repeats kept. Empty when it
// cannot be read.
func OwnResolvers(resolvConf string) []string {
	text, err := os.ReadFile(resolvConf)
	if err != nil {
		return []string{}
	}
	out := []string{}
	for _, l := range strings.Split(string(text), "\n") {
		fields := strings.Fields(l)
		if len(fields) >= 2 && fields[0] == "nameserver" {
			out = append(out, fields[1])
		}
	}
	return out
}
