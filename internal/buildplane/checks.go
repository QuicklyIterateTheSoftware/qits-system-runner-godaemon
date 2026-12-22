package buildplane

import (
	"context"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// Buildkit is the "buildkit" health check: the builder runs under the stamp
// the next image build lease would start it with. Read-only (one inspect),
// never started from here. Absent is ok (it comes up on the first image build
// lease); a stale stamp is ok with stale true (qits-2090); a stopped builder
// or a foreign container under its name fails. Java: TargetHealthChecks.buildkit.
func Buildkit(ctx context.Context, p *Plane) runner.CheckResult {
	b := p.Builder(ctx)
	container := p.Names().Builder
	dns := p.Resolvers(ctx)
	configured := p.StampWith(dns)
	resolvers := make([]any, len(dns))
	for i, s := range dns {
		resolvers[i] = s
	}
	data := map[string]any{
		"container":       container,
		"presence":        string(b.Presence),
		"state":           orNil(b.Status, b.Presence == Present || b.Presence == Foreign),
		"stamp":           orNil(b.Stamp, b.Presence == Present),
		"configuredStamp": configured,
		"resolvers":       resolvers,
		"address":         p.Names().Address(),
		"image":           p.Image(),
		"stateVolume":     p.Names().StateVolume,
	}
	switch b.Presence {
	case Absent:
		return ok("not started yet: no image build lease on this target has needed "+container, data)
	case Unknown:
		return failed("docker did not answer an inspect of "+container+": "+b.Detail, data)
	case Foreign:
		return failed("a container named "+container+" exists and is not this runner's builder (it has no "+
			StampLabel()+" label); an image build lease here will refuse it", data)
	}
	if b.Status != "running" {
		return failed(container+" is "+b.Status+"; the next image build lease starts it", data)
	}
	if configured != b.Stamp {
		data["stale"] = true
		return ok(container+" runs stamp "+b.Stamp+" but the configuration is "+configured+
			"; the next image build lease replaces it", data)
	}
	data["stale"] = false
	return ok(container+" is running, stamp "+configured, data)
}

func orNil(s string, known bool) any {
	if !known {
		return nil
	}
	return s
}

func ok(detail string, data map[string]any) runner.CheckResult {
	return runner.CheckResult{OK: true, Detail: detail, Data: data}
}

func failed(detail string, data map[string]any) runner.CheckResult {
	return runner.CheckResult{OK: false, Detail: detail, Data: data}
}
