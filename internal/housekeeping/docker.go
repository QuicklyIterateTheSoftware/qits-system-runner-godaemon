package housekeeping

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"qits.wohlben.eu/qits-integrations-golib/docker"
	"qits.wohlben.eu/qits-system-golib/protocol"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// DockerOperations answers the docker frame: one docker command on one of
// this target's own containers or volumes, or a host cleanup, answered as
// exactly one DockerResult (qits-1642). Java: DockerOperations.
//
// Ownership first: a name outside the runner's prefix is never handed to
// docker; one inside is inspected and answers NOT_FOUND unless it carries the
// owner label qits.system.runner=<targetId>, or is the runner's own process
// container (qits.system.runner.process=<targetId>) or its node mirror (the
// mirror's stamp label under the mirror's derived name), both of which may be
// read but never exec'd into, stopped or removed (REFUSED).
//
// It runs on the docker frame's own lane and shares nothing with a lease but
// the DISK_USAGE backoff instant, read and written under a short lock.
type DockerOperations struct {
	targetID string
	docker   *runner.Docker
	cleanup  *HostCleanup
	log      *slog.Logger
	// mono is the monotonic clock LIST_CONTAINERS' budget is measured on.
	mono func() time.Time
	// now is the clock the DISK_USAGE backoff is measured on.
	now func() time.Time

	ownerFilter     string
	mirrorLabel     string
	mirrorContainer string
	mirrorVolumes   map[string]bool

	mu                  sync.Mutex
	diskUsageBackoff    time.Duration
	diskUsageTimedOutAt time.Time
}

// The limits, as the Java's.
const (
	// ContainerFormat is every field docker's {{json .}} prints except Size
	// (qits-4366): {{json .}} touches Size, which makes dockerd measure every
	// container's writable layer.
	ContainerFormat = `{"Command":{{json .Command}},"CreatedAt":{{json .CreatedAt}},"ID":{{json .ID}},` +
		`"Image":{{json .Image}},"Labels":{{json .Labels}},` +
		`"LocalVolumes":{{json .LocalVolumes}},"Mounts":{{json .Mounts}},` +
		`"Names":{{json .Names}},"Networks":{{json .Networks}},` +
		`"Ports":{{json .Ports}},"RunningFor":{{json .RunningFor}},` +
		`"State":{{json .State}},"Status":{{json .Status}}}`
	// ListContainersBudget is both LIST_CONTAINERS docker ps calls together
	// (qits-4366): below qits-system's 15 s, so a listing the caller gave up
	// on is killed instead of running on.
	ListContainersBudget = 12 * time.Second
	DefaultTail          = 200
	MaxTail              = 5000
	DefaultExecSeconds   = 30
	MaxExecSeconds       = 120
	StopSeconds          = 10
	DiskUsageDeadline    = 120 * time.Second
	VolumeSizesDeadline  = docker.TimeoutVolumeUsage
	OutputCap            = 1024 * 1024
	MinSecret            = 6
	RedactedText         = "***"
)

var since = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z:.+-]{0,63}$`)

// NewDockerOperations answers for targetID with cleanup (a NewHostCleanup when nil).
func NewDockerOperations(targetID string, d *runner.Docker, cleanup *HostCleanup, log *slog.Logger) *DockerOperations {
	if cleanup == nil {
		cleanup = NewHostCleanup(targetID, d)
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	ref, err := docker.RequireReferenceOf("runner", targetID)
	owner := ""
	if err == nil {
		owner = docker.LabelFilter(identity.OwnerLabel(), ref)
	}
	return &DockerOperations{
		targetID: targetID, docker: d, cleanup: cleanup, log: log,
		mono: time.Now, now: time.Now,
		ownerFilter:     owner,
		mirrorLabel:     identity.DriverNamespace() + "mirror",
		mirrorContainer: identity.MustNodeName(targetID, "mirror"),
		mirrorVolumes: map[string]bool{
			identity.MustNodeName(targetID, "mirror-git"):       true,
			identity.MustNodeName(targetID, "mirror-state"):     true,
			identity.MustNodeName(targetID, "mirror-artifacts"): true,
			identity.MustNodeName(targetID, "mirror-images"):    true,
		},
		diskUsageBackoff: cleanup.Settings().DiskUsageBackoff,
	}
}

// SetDiskUsageBackoff is DISK_USAGE_BACKOFF (qits-4367); zero asks docker every time.
func (o *DockerOperations) SetDiskUsageBackoff(d time.Duration) {
	o.mu.Lock()
	o.diskUsageBackoff = d
	o.mu.Unlock()
}

// Answer is the one answer to request; it never panics.
func (o *DockerOperations) Answer(ctx context.Context, request protocol.Docker) (result protocol.DockerResult) {
	defer func() {
		if r := recover(); r != nil {
			o.log.Warn(fmt.Sprintf("system-runner's docker %s of %s failed: %v", request.Op, orNull(request.Name), r))
			result = failed(request.RequestID, fmt.Sprintf("docker %s failed: %v", request.Op, r))
		}
	}()
	switch request.Op {
	case protocol.DockerListContainers:
		return o.listContainers(ctx, request.RequestID)
	case protocol.DockerListVolumes:
		return o.listVolumes(ctx, request.RequestID)
	case protocol.DockerInspectContainer:
		return o.inspectContainer(ctx, request)
	case protocol.DockerLogs:
		return o.logs(ctx, request)
	case protocol.DockerExec:
		return o.exec(ctx, request)
	case protocol.DockerStop:
		return o.lifecycle(ctx, request, func(name string) ([]string, error) {
			return o.docker.Argv.StopByReference(name, StopSeconds)
		}, o.docker.Deadline+StopSeconds*time.Second)
	case protocol.DockerRemove:
		return o.lifecycle(ctx, request, func(name string) ([]string, error) {
			return o.docker.Argv.RmReferences([]string{name})
		}, o.docker.Deadline)
	case protocol.DockerInspectVolume:
		return o.inspectVolume(ctx, request)
	case protocol.DockerLogPage:
		return o.logPage(ctx, request)
	case protocol.DockerDiskUsage:
		return o.diskUsage(ctx, request.RequestID)
	case protocol.DockerVolumeSizes:
		return o.volumeSizes(ctx, request.RequestID)
	case protocol.DockerGCImages:
		return o.cleanupAnswer(request, o.cleanup.ImagesRequest(ctx, request.GC))
	case protocol.DockerGCVolumes:
		return o.cleanupAnswer(request, o.cleanup.VolumesRequest(ctx, request.GC))
	case protocol.DockerGCBuildCache:
		return o.cleanupAnswer(request, o.cleanup.BuildCacheRequest(ctx, request.GC))
	}
	return refused(request.RequestID, "no docker operation "+string(request.Op))
}

// --- the listings ------------------------------------------------------------------------------

// rows is a listing's JSON objects, as docker printed them.
type rows struct {
	status    protocol.DockerStatus
	failure   string
	items     []json.RawMessage
	truncated bool
}

func (r rows) ok() bool { return r.status == protocol.StatusOK }

func (r rows) body() string {
	parts := make([]string, len(r.items))
	for i, item := range r.items {
		parts[i] = string(item)
	}
	return "[" + strings.Join(parts, ",") + "]"
}

func (o *DockerOperations) answerOf(id string, r rows) protocol.DockerResult {
	if !r.ok() {
		return failed(id, r.failure)
	}
	return protocol.DockerResult{RequestID: id, Status: protocol.StatusOK, Body: r.body(), Truncated: r.truncated}
}

// listing is one JSON object per line; a line cut by the cap is left out, any other unreadable one fails.
func (o *DockerOperations) listing(ctx context.Context, argv []string, deadline time.Duration) rows {
	return listingOf(argv, deadline, o.docker.RunWithin(ctx, argv, deadline))
}

func listingOf(argv []string, deadline time.Duration, listed runner.DockerResult) rows {
	if listed.TimedOut {
		return rows{status: protocol.StatusFailed,
			failure: "docker did not answer within " + seconds(deadline) + "s: " + argv[1]}
	}
	if !listed.OK() {
		return rows{status: protocol.StatusFailed, failure: listed.Detail()}
	}
	out := rows{status: protocol.StatusOK, items: []json.RawMessage{}, truncated: listed.StdoutTruncated}
	for _, line := range strings.Split(listed.Stdout, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if !isObject(line) {
			if listed.StdoutTruncated {
				continue
			}
			return rows{status: protocol.StatusFailed, failure: "docker " + argv[1] + " answered a line that is no JSON object"}
		}
		out.items = append(out.items, json.RawMessage(line))
	}
	return out
}

func isObject(text string) bool {
	var m map[string]json.RawMessage
	return json.Unmarshal([]byte(text), &m) == nil && m != nil
}

// field is a row's string field; anything else reads "".
func field(row json.RawMessage, key string) string {
	var m map[string]json.RawMessage
	if json.Unmarshal(row, &m) != nil {
		return ""
	}
	var s string
	if json.Unmarshal(m[key], &s) != nil {
		return ""
	}
	return s
}

// withOwnedBy is row with "ownedBy" added last, the rest as docker spelled it.
func withOwnedBy(row json.RawMessage, who string) json.RawMessage {
	text := strings.TrimSpace(string(row))
	inner := strings.TrimSpace(text[1 : len(text)-1])
	tail := `"ownedBy":` + strconv.Quote(who) + "}"
	if inner == "" {
		return json.RawMessage("{" + tail)
	}
	return json.RawMessage(text[:len(text)-1] + "," + tail)
}

func seconds(d time.Duration) string { return strconv.FormatInt(int64(d/time.Second), 10) }

// listContainers is the owner-labelled containers, then the node mirror's,
// each row with ownedBy. Both calls share one ListContainersBudget: the
// mirror's listing gets what the first left, and a spent budget fails.
func (o *DockerOperations) listContainers(ctx context.Context, id string) protocol.DockerResult {
	budget := ListContainersBudget
	start := o.mono()
	labelledArgv, err := o.docker.Argv.PsFiltered(true, []string{o.ownerFilter}, ContainerFormat)
	if err != nil || o.ownerFilter == "" {
		return failed(id, "the runner id names no owner label")
	}
	labelled := o.listing(ctx, labelledArgv, budget)
	if !labelled.ok() {
		return o.answerOf(id, labelled)
	}
	remaining := budget - o.mono().Sub(start)
	mirrorArgv, err := o.docker.Argv.PsFiltered(true, []string{docker.LabelPresent(o.mirrorLabel)}, ContainerFormat)
	if err != nil {
		return failed(id, err.Error())
	}
	if remaining <= 0 {
		return failed(id, "docker did not answer within "+seconds(budget)+"s: "+mirrorArgv[1])
	}
	mirror := o.listing(ctx, mirrorArgv, remaining)
	if !mirror.ok() {
		return o.answerOf(id, mirror)
	}
	out := rows{status: protocol.StatusOK, truncated: labelled.truncated || mirror.truncated}
	listed := map[string]bool{}
	for _, row := range labelled.items {
		out.items = append(out.items, withOwnedBy(row, "label"))
		listed[field(row, "Names")] = true
	}
	for _, row := range mirror.items {
		name := field(row, "Names")
		if name == o.mirrorContainer && !listed[name] {
			listed[name] = true
			out.items = append(out.items, withOwnedBy(row, "mirror"))
		}
	}
	return o.answerOf(id, out)
}

// ownedVolumes is the labelled volumes, then the node mirror's, then those an
// owned container mounts that carry no label of this target, each with ownedBy.
func (o *DockerOperations) ownedVolumes(ctx context.Context) rows {
	fail := func(why string) rows { return rows{status: protocol.StatusFailed, failure: why} }
	if o.ownerFilter == "" {
		return fail("the runner id names no owner label")
	}
	labelledArgv, err := o.docker.Argv.VolumeLsFiltered([]string{o.ownerFilter}, "{{json .}}")
	if err != nil {
		return fail(err.Error())
	}
	labelled := o.listing(ctx, labelledArgv, o.docker.Deadline)
	if !labelled.ok() {
		return labelled
	}
	mirrorArgv, err := o.docker.Argv.VolumeLsFiltered([]string{docker.LabelPresent(o.mirrorLabel)}, "{{json .}}")
	if err != nil {
		return fail(err.Error())
	}
	mirror := o.listing(ctx, mirrorArgv, o.docker.Deadline)
	if !mirror.ok() {
		return mirror
	}
	mounted, why := o.mountedVolumes(ctx)
	if why != "" {
		return fail(why)
	}
	out := rows{status: protocol.StatusOK, items: []json.RawMessage{}, truncated: labelled.truncated || mirror.truncated}
	listed := map[string]bool{}
	for _, row := range labelled.items {
		out.items = append(out.items, withOwnedBy(row, "label"))
		listed[field(row, "Name")] = true
	}
	for _, row := range mirror.items {
		name := field(row, "Name")
		if o.mirrorVolumes[name] && !listed[name] {
			listed[name] = true
			out.items = append(out.items, withOwnedBy(row, "mirror"))
		}
	}
	var unlisted []string
	for _, name := range mounted {
		if !listed[name] {
			unlisted = append(unlisted, name)
		}
	}
	if len(unlisted) > 0 {
		all := o.listing(ctx, o.docker.Argv.VolumeLs("{{json .}}"), o.docker.Deadline)
		if !all.ok() {
			return all
		}
		byName := map[string]json.RawMessage{}
		for _, row := range all.items {
			byName[field(row, "Name")] = row
		}
		for _, name := range unlisted {
			if row, ok := byName[name]; ok {
				out.items = append(out.items, withOwnedBy(row, "mount"))
			}
		}
		out.truncated = out.truncated || all.truncated
	}
	return out
}

func (o *DockerOperations) listVolumes(ctx context.Context, id string) protocol.DockerResult {
	return o.answerOf(id, o.ownedVolumes(ctx))
}

// diskUsage is `docker system df` as {"types": [...]}, under its own deadline;
// within DiskUsageBackoff after a timeout docker is not asked again (qits-4367).
func (o *DockerOperations) diskUsage(ctx context.Context, id string) protocol.DockerResult {
	o.mu.Lock()
	timedOutAt, backoff := o.diskUsageTimedOutAt, o.diskUsageBackoff
	o.mu.Unlock()
	now := o.now()
	if !timedOutAt.IsZero() && now.Before(timedOutAt.Add(backoff)) {
		at := instant(timedOutAt)
		return failed(id, "docker system df did not answer within "+seconds(DiskUsageDeadline)+"s at "+at+
			": the runner is backing off since "+at+" and asks docker again from "+instant(timedOutAt.Add(backoff)))
	}
	argv := o.docker.Argv.SystemDfFormat("{{json .}}")
	listed := o.docker.RunWithin(ctx, argv, DiskUsageDeadline)
	o.mu.Lock()
	if listed.TimedOut {
		o.diskUsageTimedOutAt = o.now()
	} else {
		o.diskUsageTimedOutAt = time.Time{}
	}
	o.mu.Unlock()
	types := listingOf(argv, DiskUsageDeadline, listed)
	if !types.ok() {
		return o.answerOf(id, types)
	}
	return protocol.DockerResult{RequestID: id, Status: protocol.StatusOK,
		Body: `{"types":` + types.body() + "}", Truncated: types.truncated}
}

// instant is Java's Instant.toString.
func instant(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// volumeSize is one VOLUME_SIZES row; a size or count docker did not measure is null, never 0.
type volumeSize struct {
	Name      string `json:"name"`
	OwnedBy   string `json:"ownedBy"`
	SizeBytes *int64 `json:"sizeBytes"`
	Links     *int64 `json:"links"`
}

// volumeSizes is `docker system df -v` for the volumes LIST_VOLUMES answers,
// as {"volumes": [...]}. The owned set is read first, so a docker that cannot
// list fails before the slow walk; a df -v cut by the cap fails.
func (o *DockerOperations) volumeSizes(ctx context.Context, id string) protocol.DockerResult {
	owned := o.ownedVolumes(ctx)
	if !owned.ok() {
		return o.answerOf(id, owned)
	}
	df := o.docker.RunWithin(ctx, o.docker.Argv.SystemDfVolumes(), VolumeSizesDeadline)
	switch {
	case df.TimedOut:
		return failed(id, "docker did not answer within "+seconds(VolumeSizesDeadline)+"s: docker system df -v")
	case !df.OK():
		return failed(id, "docker system df -v failed: "+df.Detail())
	case df.StdoutTruncated:
		return failed(id, "docker system df -v answered more than the runner reads ("+
			strconv.Itoa(docker.StdoutCap)+" bytes): the sizes are not read short")
	}
	usage := map[string]docker.VolumeUsage{}
	for _, v := range docker.ReadVolumeUsage(df.Stdout) {
		usage[v.Name] = v
	}
	measured := func(v int64) *int64 {
		if v == docker.VolumeUsageUnknown {
			return nil
		}
		return &v
	}
	out := []volumeSize{}
	for _, row := range owned.items {
		name := field(row, "Name")
		r := volumeSize{Name: name, OwnedBy: field(row, "ownedBy")}
		if v, ok := usage[name]; ok {
			r.SizeBytes, r.Links = measured(v.SizeBytes), measured(v.Links)
		}
		out = append(out, r)
	}
	return protocol.DockerResult{RequestID: id, Status: protocol.StatusOK,
		Body: encode(map[string]any{"volumes": out}), Truncated: owned.truncated}
}

// cleanupAnswer is a host cleanup's answer: its report, a malformed request
// REFUSED, a listing docker did not answer whole FAILED; logged with its counts.
func (o *DockerOperations) cleanupAnswer(request protocol.Docker, report Report) protocol.DockerResult {
	if report.Refused {
		return refused(request.RequestID, report.Failure)
	}
	if !report.OK() {
		o.log.Warn(fmt.Sprintf("system-runner's docker %s failed: %s", request.Op, report.Failure))
		return failed(request.RequestID, fmt.Sprintf("docker %s failed: %s", request.Op, report.Failure))
	}
	o.log.Info(fmt.Sprintf("system-runner's docker %s, asked by its host: %s", request.Op, report.Summary()))
	return ok(request.RequestID, report.Encode())
}

// --- one container -----------------------------------------------------------------------------

// lookup is what a request about one container found: the answer already, or
// the container. readOnly is the runner's own process container or its mirror.
type lookup struct {
	answer    *protocol.DockerResult
	inspected json.RawMessage
	readOnly  bool
	secrets   []string
}

func answered(r protocol.DockerResult) lookup { return lookup{answer: &r} }

type inspectedContainer struct {
	Config struct {
		Env    []any             `json:"Env"`
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
	Mounts []struct {
		Type string `json:"Type"`
		Name string `json:"Name"`
	} `json:"Mounts"`
}

func (o *DockerOperations) container(ctx context.Context, request protocol.Docker) lookup {
	id := request.RequestID
	if request.Name == nil || !ownsName(*request.Name) || !safeName(*request.Name) {
		return answered(notFound(id, "container", request.Name))
	}
	name := *request.Name
	argv, err := o.docker.Argv.InspectTypeContainers([]string{name})
	if err != nil {
		return answered(notFound(id, "container", request.Name))
	}
	inspected := o.docker.Run(ctx, argv)
	if !inspected.OK() {
		return answered(o.missingOrFailed(request, inspected))
	}
	var all []json.RawMessage
	if err := json.Unmarshal([]byte(strings.TrimSpace(inspected.Stdout)), &all); err != nil {
		return answered(failed(id, fmt.Sprintf("docker %s failed: docker inspect answered no JSON array", request.Op)))
	}
	if len(all) == 0 {
		return answered(notFound(id, "container", request.Name))
	}
	var c inspectedContainer
	if err := json.Unmarshal(all[0], &c); err != nil {
		return answered(failed(id, fmt.Sprintf("docker %s failed: docker inspect answered no container", request.Op)))
	}
	labels := c.Config.Labels
	owned := labels[identity.OwnerLabel()] == o.targetID
	process := labels[identity.ProcessLabel()] == o.targetID
	_, stamped := labels[o.mirrorLabel]
	mirror := name == o.mirrorContainer && stamped
	if !owned && !process && !mirror {
		return answered(notFound(id, "container", request.Name))
	}
	return lookup{inspected: all[0], readOnly: (process || mirror) && !owned, secrets: Secrets(c.Config.Env)}
}

func (o *DockerOperations) inspectContainer(ctx context.Context, request protocol.Docker) protocol.DockerResult {
	found := o.container(ctx, request)
	if found.answer != nil {
		return *found.answer
	}
	return ok(request.RequestID, string(found.inspected))
}

func (o *DockerOperations) logs(ctx context.Context, request protocol.Docker) protocol.DockerResult {
	if request.Since != nil && !since.MatchString(*request.Since) {
		return refused(request.RequestID, "since is not a time docker reads: "+*request.Since)
	}
	found := o.container(ctx, request)
	if found.answer != nil {
		return *found.answer
	}
	argv, err := o.docker.Argv.LogsTailSince(*request.Name, Tail(request.Tail), request.Since)
	if err != nil {
		return refused(request.RequestID, err.Error())
	}
	logs := o.docker.Run(ctx, argv)
	if !logs.OK() {
		return o.missingOrFailed(request, logs)
	}
	// docker logs writes the container's stdout to its stdout and its stderr to
	// its stderr; both are the log.
	body, cut := Cap(Redact(logs.Stdout+logs.Stderr, found.secrets), OutputCap)
	truncated := cut || logs.StdoutTruncated || utf8.RuneCountInString(logs.Stderr) >= docker.StderrTailChars
	return protocol.DockerResult{RequestID: request.RequestID, Status: protocol.StatusOK, Body: body, Truncated: truncated}
}

// logPage is one page of a container's log (qits-3372): `docker logs
// --timestamps --since <since>`, from 0 when none is given; stdout alone,
// redacted, its head up to OutputCap and, when cut, cut back to whole lines.
func (o *DockerOperations) logPage(ctx context.Context, request protocol.Docker) protocol.DockerResult {
	from := "0"
	if request.Since != nil && strings.TrimSpace(*request.Since) != "" {
		from = *request.Since
	}
	if !since.MatchString(from) {
		return refused(request.RequestID, "since is not a time docker reads: "+from)
	}
	found := o.container(ctx, request)
	if found.answer != nil {
		return *found.answer
	}
	argv, err := o.docker.Argv.LogsSince(*request.Name, from)
	if err != nil {
		return refused(request.RequestID, err.Error())
	}
	logs := o.docker.Run(ctx, argv)
	if !logs.OK() {
		return o.missingOrFailed(request, logs)
	}
	body, cut := Cap(Redact(logs.Stdout, found.secrets), OutputCap)
	more := cut || logs.StdoutTruncated
	if more {
		body = WholeLines(body)
	}
	return protocol.DockerResult{RequestID: request.RequestID, Status: protocol.StatusOK, Body: body, Truncated: more}
}

// WholeLines is text up to and with its last newline; all of it when it has none.
func WholeLines(text string) string {
	if last := strings.LastIndexByte(text, '\n'); last >= 0 {
		return text[:last+1]
	}
	return text
}

// exec is `docker exec <name> <argv...>`: no -i, no -t. At the deadline the
// CLI is killed and the answer is FAILED.
func (o *DockerOperations) exec(ctx context.Context, request protocol.Docker) protocol.DockerResult {
	if len(request.Argv) == 0 {
		return refused(request.RequestID, "an exec needs a command")
	}
	found := o.container(ctx, request)
	if found.answer != nil {
		return *found.answer
	}
	if found.readOnly {
		return o.readOnly(request)
	}
	secs := ExecSeconds(request.TimeoutSeconds)
	argv, err := o.docker.Argv.Exec(*request.Name, request.Argv)
	if err != nil {
		return refused(request.RequestID, "an exec needs a command: "+err.Error())
	}
	ran := o.docker.RunWithin(ctx, argv, time.Duration(secs)*time.Second)
	if ran.TimedOut {
		return failed(request.RequestID, "the exec did not finish within "+strconv.Itoa(secs)+"s")
	}
	if ran.ExitCode == -1 {
		return failed(request.RequestID, ran.Detail())
	}
	out, outCut := Cap(Redact(ran.Stdout, found.secrets), OutputCap)
	errText, errCut := Cap(Redact(ran.Stderr, found.secrets), OutputCap)
	truncated := outCut || errCut || ran.StdoutTruncated || utf8.RuneCountInString(ran.Stderr) >= docker.StderrTailChars
	return protocol.DockerResult{RequestID: request.RequestID, Status: protocol.StatusOK, Body: out,
		Truncated: truncated, ExitCode: ptr(ran.ExitCode), Stderr: &errText}
}

// lifecycle is argv of the name, once the name is this target's and not the runner's own.
func (o *DockerOperations) lifecycle(ctx context.Context, request protocol.Docker,
	argvOf func(string) ([]string, error), deadline time.Duration) protocol.DockerResult {
	found := o.container(ctx, request)
	if found.answer != nil {
		return *found.answer
	}
	if found.readOnly {
		return o.readOnly(request)
	}
	argv, err := argvOf(*request.Name)
	if err != nil {
		return failed(request.RequestID, fmt.Sprintf("docker %s failed: %v", request.Op, err))
	}
	done := o.docker.RunWithin(ctx, argv, deadline)
	if !done.OK() {
		return o.missingOrFailed(request, done)
	}
	o.log.Info(fmt.Sprintf("system-runner's docker %s of %s, asked by its host", request.Op, *request.Name))
	return ok(request.RequestID, strings.TrimSpace(done.Stdout))
}

func (o *DockerOperations) readOnly(request protocol.Docker) protocol.DockerResult {
	what := " is this runner's own container"
	if orNull(request.Name) == o.mirrorContainer {
		what = " is this runner's node mirror (qits targets reset-mirror replaces it)"
	}
	return refused(request.RequestID, orNull(request.Name)+what+": no "+string(request.Op)+" through it")
}

// --- one volume --------------------------------------------------------------------------------

// inspectVolume is `docker volume inspect` alone: owned by the owner label,
// one of the mirror's volumes under its stamp label, or mounted by an owned
// container. A name outside the prefix is inspected only once an owned
// container is found mounting it.
func (o *DockerOperations) inspectVolume(ctx context.Context, request protocol.Docker) protocol.DockerResult {
	id := request.RequestID
	if request.Name == nil || !safeName(*request.Name) {
		return notFound(id, "volume", request.Name)
	}
	name := *request.Name
	var mounted []string
	haveMounted := false
	if !ownsName(name) {
		m, why := o.mountedVolumes(ctx)
		if why != "" {
			return failed(id, why)
		}
		mounted, haveMounted = m, true
		if !contains(mounted, name) {
			return notFound(id, "volume", request.Name)
		}
	}
	argv, err := o.docker.Argv.VolumeInspect(name)
	if err != nil {
		return notFound(id, "volume", request.Name)
	}
	inspected := o.docker.Run(ctx, argv)
	if !inspected.OK() {
		return o.missingOrFailed(request, inspected)
	}
	var all []json.RawMessage
	if err := json.Unmarshal([]byte(strings.TrimSpace(inspected.Stdout)), &all); err != nil {
		return failed(id, fmt.Sprintf("docker %s failed: docker volume inspect answered no JSON array", request.Op))
	}
	if len(all) == 0 {
		return notFound(id, "volume", request.Name)
	}
	var v struct {
		Labels map[string]string `json:"Labels"`
	}
	_ = json.Unmarshal(all[0], &v)
	_, stamped := v.Labels[o.mirrorLabel]
	if v.Labels[identity.OwnerLabel()] == o.targetID || (o.mirrorVolumes[name] && stamped) {
		return ok(id, string(all[0]))
	}
	if !haveMounted {
		m, why := o.mountedVolumes(ctx)
		if why != "" {
			return failed(id, why)
		}
		mounted = m
	}
	if contains(mounted, name) {
		return ok(id, string(all[0]))
	}
	return notFound(id, "volume", request.Name)
}

// mountedVolumes is every named volume a container carrying the owner label
// mounts, read from `docker inspect` of those containers; or why docker could not say.
func (o *DockerOperations) mountedVolumes(ctx context.Context) ([]string, string) {
	if o.ownerFilter == "" {
		return nil, "the runner id names no owner label"
	}
	psArgv, err := o.docker.Argv.PsAllQuietSeparate(true, []string{o.ownerFilter})
	if err != nil {
		return nil, err.Error()
	}
	ids := o.docker.Run(ctx, psArgv)
	if !ids.OK() {
		return nil, ids.Detail()
	}
	var containers []string
	for _, line := range strings.Split(ids.Stdout, "\n") {
		if c := strings.TrimSpace(line); c != "" && safeName(c) {
			containers = append(containers, c)
		}
	}
	names := []string{}
	if len(containers) == 0 {
		return names, ""
	}
	inspectArgv, err := o.docker.Argv.InspectTypeContainers(containers)
	if err != nil {
		return nil, err.Error()
	}
	inspected := o.docker.Run(ctx, inspectArgv)
	if !inspected.OK() && strings.TrimSpace(inspected.Stdout) == "" {
		// A container removed between the two calls fails the inspect but docker
		// still prints the others; nothing printed is every one, or no answer.
		if runner.Absent(inspected.Detail()) && !inspected.TimedOut {
			return names, ""
		}
		return nil, inspected.Detail()
	}
	var all []inspectedContainer
	if err := json.Unmarshal([]byte(strings.TrimSpace(inspected.Stdout)), &all); err != nil {
		return nil, "docker inspect of the owned containers answered no JSON array"
	}
	for _, c := range all {
		if c.Config.Labels[identity.OwnerLabel()] != o.targetID {
			continue
		}
		for _, m := range c.Mounts {
			if m.Type == "volume" && safeName(m.Name) && !contains(names, m.Name) {
				names = append(names, m.Name)
			}
		}
	}
	return names, ""
}

func contains(list []string, s string) bool {
	for _, e := range list {
		if e == s {
			return true
		}
	}
	return false
}

// --- the pieces --------------------------------------------------------------------------------

// Tail is logs --tail: DefaultTail unless asked, never more than MaxTail.
func Tail(asked *int) int {
	if asked == nil || *asked < 1 {
		return DefaultTail
	}
	return min(*asked, MaxTail)
}

// ExecSeconds is an exec's deadline: DefaultExecSeconds unless asked, never more than MaxExecSeconds.
func ExecSeconds(asked *int) int {
	if asked == nil || *asked < 1 {
		return DefaultExecSeconds
	}
	return min(*asked, MaxExecSeconds)
}

// Secrets is the values to redact from a container's Config.Env: each
// KEY=VALUE whose key is secret and whose value is at least MinSecret long,
// longest first, so a secret containing another is replaced whole.
func Secrets(env []any) []string {
	seen := map[string]bool{}
	var values []string
	for _, entry := range env {
		variable, isString := entry.(string)
		if !isString {
			continue
		}
		eq := strings.IndexByte(variable, '=')
		if eq <= 0 {
			continue
		}
		value := variable[eq+1:]
		if IsSecretKey(variable[:eq]) && utf8.RuneCountInString(value) >= MinSecret && !seen[value] {
			seen[value] = true
			values = append(values, value)
		}
	}
	sort.SliceStable(values, func(i, j int) bool {
		return utf8.RuneCountInString(values[i]) > utf8.RuneCountInString(values[j])
	})
	return values
}

// Redact replaces every secret in text with RedactedText.
func Redact(text string, secrets []string) string {
	for _, s := range secrets {
		text = strings.ReplaceAll(text, s, RedactedText)
	}
	return text
}

// Cap cuts text to at most maxBytes UTF-8 bytes, never inside a character.
func Cap(text string, maxBytes int) (string, bool) {
	if len(text) <= maxBytes {
		return text, false
	}
	cut := 0
	for i, r := range text {
		w := utf8.RuneLen(r)
		if w < 0 {
			w = 1
		}
		if i+w > maxBytes {
			break
		}
		cut = i + w
	}
	return text[:cut], true
}

// missingOrFailed: the thing went away meanwhile, or docker could not say.
func (o *DockerOperations) missingOrFailed(request protocol.Docker, r runner.DockerResult) protocol.DockerResult {
	if !r.TimedOut && runner.Absent(r.Detail()) {
		what := "container"
		if request.Op == protocol.DockerInspectVolume {
			what = "volume"
		}
		return notFound(request.RequestID, what, request.Name)
	}
	return failed(request.RequestID, r.Detail())
}

func ok(id, body string) protocol.DockerResult {
	return protocol.DockerResult{RequestID: id, Status: protocol.StatusOK, Body: body}
}

func notFound(id, what string, name *string) protocol.DockerResult {
	return protocol.DockerResult{RequestID: id, Status: protocol.StatusNotFound,
		Body: "no " + what + " " + orNull(name) + " of this target"}
}

func refused(id, why string) protocol.DockerResult {
	return protocol.DockerResult{RequestID: id, Status: protocol.StatusRefused, Body: why}
}

func failed(id, why string) protocol.DockerResult {
	return protocol.DockerResult{RequestID: id, Status: protocol.StatusFailed, Body: why}
}
