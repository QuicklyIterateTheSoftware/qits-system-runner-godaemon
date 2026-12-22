package health

import (
	"context"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// workID is the belt on a listed id or name before it is inspected.
// Java: LifecycleArgv.requireWorkId.
var workID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,254}$`)

// NodeInventory is the "nodeInventory" check: what docker says about this
// runner's own containers and volumes, read-only. Its data:
//
//	containers:      [{name, id, rowId|null, state, startedAt|null, finishedAt|null, exitCode|null, image}]
//	volumes:         [{name, rowId|null, createdAt|null}]
//	runnerContainer: {name, id, version, startedAt|null} | null
func NodeInventory(d *runner.Docker, runnerID, version string) runner.HealthCheck {
	containerFormat := "{{.Id}}|{{.Name}}|{{.State.Status}}|{{.State.StartedAt}}|{{.State.FinishedAt}}" +
		"|{{.State.ExitCode}}|{{.Config.Image}}|{{index .Config.Labels \"" + identity.WorkLabel() +
		"\"}}|{{index .Config.Labels \"" + identity.VersionLabel() + "\"}}"
	volumeFormat := "{{.Name}}|{{.CreatedAt}}|{{index .Labels \"" + identity.WorkLabel() + "\"}}"
	return runner.HealthCheckFunc{CheckName: "nodeInventory", Fn: func(ctx context.Context) runner.CheckResult {
		n := nodeInventory{d: d, ctx: ctx, containerFormat: containerFormat, volumeFormat: volumeFormat}
		return n.run(runnerID, version)
	}}
}

type nodeInventory struct {
	d               *runner.Docker
	ctx             context.Context
	containerFormat string
	volumeFormat    string
	errors          []string
}

func (n *nodeInventory) run(runnerID, version string) runner.CheckResult {
	containers := []any{}
	for _, id := range n.list("label="+identity.OwnerLabel()+"="+runnerID, "containers") {
		if c, _, ok := n.inspectContainer(id); ok {
			containers = append(containers, c)
		}
	}
	sort.SliceStable(containers, func(i, j int) bool {
		return name(containers[i]) < name(containers[j])
	})
	volumes := []any{}
	listed := n.d.Run(n.ctx, n.d.Argv.VolumeLsByLabels(map[string]string{identity.OwnerLabel(): runnerID}))
	if !listed.OK() {
		n.errors = append(n.errors, "could not list the volumes: "+listed.Detail())
	} else {
		for _, v := range strings.Fields(listed.Stdout) {
			if vol, ok := n.inspectVolume(v); ok {
				volumes = append(volumes, vol)
			}
		}
	}
	sort.SliceStable(volumes, func(i, j int) bool { return name(volumes[i]) < name(volumes[j]) })
	var runnerContainer any
	self := identity.ContainerName(runnerID, version)
	for _, id := range n.list("label="+identity.ProcessLabel()+"="+runnerID, "runner containers") {
		if c, v, ok := n.inspectContainer(id); ok && c["name"] == self {
			runnerContainer = map[string]any{"name": c["name"], "id": c["id"], "version": v, "startedAt": c["startedAt"]}
		}
	}
	data := map[string]any{"containers": containers, "volumes": volumes, "runnerContainer": runnerContainer}
	counted := strconv.Itoa(len(containers)) + " container(s), " + strconv.Itoa(len(volumes)) + " volume(s), "
	if runnerContainer == nil {
		counted += "no runner container"
	} else {
		counted += "runner container " + self
	}
	if len(n.errors) == 0 {
		return runner.CheckResult{OK: true, Detail: counted, Data: data}
	}
	return runner.CheckResult{OK: false, Detail: strings.Join(n.errors, "; ") + " (read: " + counted + ")", Data: data}
}

func name(v any) string {
	if m, ok := v.(map[string]any); ok {
		if s, ok := m["name"].(string); ok {
			return s
		}
	}
	return "null"
}

func (n *nodeInventory) list(filter, what string) []string {
	argv, err := n.d.Argv.PsAllQuiet([]string{filter})
	if err != nil {
		n.errors = append(n.errors, "could not list the "+what+": "+err.Error())
		return nil
	}
	r := n.d.Run(n.ctx, argv)
	if !r.OK() {
		n.errors = append(n.errors, "could not list the "+what+": "+r.Detail())
		return nil
	}
	return strings.Fields(r.Stdout)
}

func (n *nodeInventory) inspect(object string, argv func(string) ([]string, error)) (string, bool) {
	if !workID.MatchString(object) {
		n.errors = append(n.errors, "docker listed a name this runner does not read: "+object)
		return "", false
	}
	a, err := argv(object)
	if err != nil {
		n.errors = append(n.errors, "docker listed a name this runner does not read: "+object)
		return "", false
	}
	r := n.d.Run(n.ctx, a)
	if !r.OK() {
		if !r.TimedOut && DockerSaysAbsent(r.Detail()) {
			return "", false
		}
		n.errors = append(n.errors, "docker did not answer an inspect of "+object+": "+r.Detail())
		return "", false
	}
	line := strings.TrimSpace(r.Stdout)
	if line == "" {
		n.errors = append(n.errors, "docker answered an empty inspect of "+object)
		return "", false
	}
	return line, true
}

func (n *nodeInventory) inspectContainer(id string) (map[string]any, any, bool) {
	line, ok := n.inspect(id, func(ref string) ([]string, error) {
		return n.d.Argv.InspectTypeContainerFormat(ref, n.containerFormat)
	})
	if !ok {
		return nil, nil, false
	}
	f := strings.Split(line, "|")
	if len(f) < 9 {
		n.errors = append(n.errors, "docker answered an unreadable inspect of "+id)
		return nil, nil, false
	}
	nm := value(f[1])
	if s, ok := nm.(string); ok {
		nm = strings.TrimPrefix(s, "/")
	}
	return map[string]any{
		"name": nm, "id": value(f[0]), "rowId": rowID(value(f[7])), "state": value(f[2]),
		"startedAt": dockerTime(value(f[3])), "finishedAt": dockerTime(value(f[4])),
		"exitCode": exitCode(value(f[5])), "image": value(f[6]),
	}, value(f[8]), true
}

func (n *nodeInventory) inspectVolume(v string) (map[string]any, bool) {
	line, ok := n.inspect(v, func(ref string) ([]string, error) {
		return n.d.Argv.VolumeInspectFormat(ref, n.volumeFormat)
	})
	if !ok {
		return nil, false
	}
	f := strings.Split(line, "|")
	if len(f) < 3 {
		n.errors = append(n.errors, "docker answered an unreadable inspect of "+v)
		return nil, false
	}
	nm := value(f[0])
	if nm == nil {
		nm = v
	}
	return map[string]any{"name": nm, "rowId": rowID(value(f[2])), "createdAt": dockerTime(value(f[1]))}, true
}

// value is a field as docker printed it; nil for nothing or "<no value>".
func value(field string) any {
	v := strings.TrimSpace(field)
	if v == "" || v == "<no value>" {
		return nil
	}
	return v
}

func dockerTime(v any) any {
	if v == DockerZeroTime {
		return nil
	}
	return v
}

func rowID(v any) any {
	s, ok := v.(string)
	if !ok {
		return nil
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return nil
	}
	return n
}

func exitCode(v any) any {
	s, ok := v.(string)
	if !ok {
		return nil
	}
	if n, err := strconv.Atoi(s); err == nil {
		return n
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return int(f)
	}
	return nil
}
