// Package fakedocker is the leases area's test docker: the Go port of the
// toolkit's testing.FakeDocker, answering in process through the runner's
// RunSeparate seam (runner.NewFakeDocker) instead of a shell script, so a
// test never forks a process and the module keeps its one main package.
//
// It records every call (the argv without the binary) and answers in one of
// two ways, exactly as the Java fake:
//
//   - Scripted: the key is the first argument, or the first two joined by "-"
//     for image/network/volume ("volume-create"); "run --rm" is "run-rm". A
//     more specific answer wins: "<key>+<last argument>" with everything
//     outside [A-Za-z0-9._-] made "_" (AnswerFor). A "run-rm" with no answer
//     of its own falls back to "run+<last>", then "run". Hang makes the call
//     wait before it answers: a hang not shorter than the call's deadline is
//     a timeout, as the process seam reports one.
//   - Stateful, when nothing is scripted: containers and volumes with labels.
//     run makes a container (a taken name is exit 125), an attached run --rm
//     leaves none, rm removes, ps lists by exact label=k=v or label=k filters
//     (any other filter matches nothing), volume create/ls/rm the same for
//     volumes, volume create keeping its --driver and --opt too. A run -d
//     container is running, an attached one exited (SetState changes it);
//     inspect renders its format over the container (.State.Status,
//     .Config.Image, .Config.Labels, .Args, .Name; json), exec into one that
//     does not run is docker's refusal, and exec of `ps -o pid,args` lists
//     the processes Processes gave it. Inspect and exec of a container the fake does not hold
//     answer exit 0 and silence, unless Modelled made them docker's "no such"
//     (qits-5028). Every other verb answers exit 0 and silence.
//
// Answers can also be a function (Func), for a test that needs to see the
// argv or change the answer per call.
package fakedocker

import (
	"context"
	"encoding/json"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"sync"
	"text/template"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/docker"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// Binary is what the fake's calls name as argv[0].
const Binary = "docker"

// Answer is one scripted answer.
type Answer struct {
	Code int
	Out  string
	Err  string
}

// Func answers a call itself: ok false falls through to the next rule.
type Func func(argv []string) (a Answer, ok bool)

// Fake is one node's docker.
type Fake struct {
	mu         sync.Mutex
	answers    map[string]Answer
	hangs      map[string]hang
	funcs      []Func
	calls      [][]string
	containers map[string]map[string]string
	images     map[string]string
	states     map[string]string
	args       map[string][]string
	procs      map[string][]string
	volumes    map[string]map[string]string
	volumeOpts map[string]map[string]string
	// volumeMade is, by volume, which create made it (VolumeMade).
	volumeMade map[string]int
	modelled   bool
	seq        int
	// Started, when set, is called at the start of every call (after it is recorded).
	started func(argv []string)
}

// New is an empty node.
func New() *Fake {
	return &Fake{
		answers:    map[string]Answer{},
		hangs:      map[string]hang{},
		containers: map[string]map[string]string{},
		images:     map[string]string{},
		states:     map[string]string{},
		args:       map[string][]string{},
		procs:      map[string][]string{},
		volumes:    map[string]map[string]string{},
		volumeOpts: map[string]map[string]string{},
		volumeMade: map[string]int{},
	}
}

// Modelled makes inspect and exec of a container the fake does not hold
// answer as docker does, "No such container", instead of exit 0 and silence.
func (f *Fake) Modelled() *Fake {
	f.mu.Lock()
	f.modelled = true
	f.mu.Unlock()
	return f
}

// Holds reports whether the fake holds the container name.
func (f *Fake) Holds(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.containers[name]
	return ok
}

// SetState makes a container the fake holds running, exited, ...
func (f *Fake) SetState(name, state string) *Fake {
	f.mu.Lock()
	f.states[name] = state
	f.mu.Unlock()
	return f
}

// State is a container's state, "" when the fake does not hold it.
func (f *Fake) State(name string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.states[name]
}

// Image is the image a container was run from.
func (f *Fake) Image(name string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.images[name]
}

// Processes is what `exec <container> ps -o pid,args` lists: each the args of one process.
func (f *Fake) Processes(name string, args ...string) *Fake {
	f.mu.Lock()
	f.procs[name] = append([]string(nil), args...)
	f.mu.Unlock()
	return f
}

// VolumeOptions is the --driver (as "driver") and every --opt a volume was created with.
func (f *Fake) VolumeOptions(name string) map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return copyMap(f.volumeOpts[name])
}

// Docker is a runner docker over this fake, with deadline as its default,
// and its Driver (integrations-golib's) over the same fake.
func (f *Fake) Docker(deadline time.Duration) *runner.Docker {
	d := runner.NewFakeDocker(Binary, deadline, f.Run)
	d.Driver = docker.NewDriver(Binary, d.Namespace, func() string { return "" }, docker.WithRunner(driverRunner{f}), docker.WithLogger(slog.New(slog.DiscardHandler)))
	return d
}

// driverRunner is the driver's process seam over the fake: stdout then stderr, as one output.
type driverRunner struct{ f *Fake }

func (r driverRunner) Run(ctx context.Context, argv []string, _ map[string]string, timeout time.Duration, _ int) docker.Result {
	s := r.f.Run(ctx, argv, timeout)
	return docker.Result{ExitCode: s.ExitCode, Output: s.Stdout + s.StderrTail, TimedOut: s.TimedOut}
}

// OnStart calls fn at the start of every call, outside the fake's lock.
func (f *Fake) OnStart(fn func(argv []string)) *Fake {
	f.mu.Lock()
	f.started = fn
	f.mu.Unlock()
	return f
}

var unsafe = regexp.MustCompile(`[^A-Za-z0-9._-]`)

// Safe is an object as an answer key spells it.
func Safe(object string) string { return unsafe.ReplaceAllString(object, "_") }

// Answer makes key answer with code, out and err.
func (f *Fake) Answer(key string, code int, out, err string) *Fake {
	f.mu.Lock()
	f.answers[key] = Answer{Code: code, Out: out, Err: err}
	f.mu.Unlock()
	return f
}

// AnswerFor makes key answer so only when its last argument is object.
func (f *Fake) AnswerFor(key, object string, code int, out, err string) *Fake {
	return f.Answer(key+"+"+Safe(object), code, out, err)
}

// Unanswer drops key's scripted answer.
func (f *Fake) Unanswer(key string) *Fake {
	f.mu.Lock()
	delete(f.answers, key)
	f.mu.Unlock()
	return f
}

// hang is one key's wait; ended is closed when Hang(key, 0) ends it.
type hang struct {
	d     time.Duration
	ended chan struct{}
}

// Hang makes key wait d before it answers; 0 ends the hang, and a call
// already waiting in it answers at once, as docker answering after all.
// A new d for a key leaves the calls already waiting at the old one.
func (f *Fake) Hang(key string, d time.Duration) *Fake {
	f.mu.Lock()
	if old, ok := f.hangs[key]; ok && d <= 0 {
		close(old.ended)
	}
	if d <= 0 {
		delete(f.hangs, key)
	} else if old, ok := f.hangs[key]; ok {
		f.hangs[key] = hang{d: d, ended: old.ended}
	} else {
		f.hangs[key] = hang{d: d, ended: make(chan struct{})}
	}
	f.mu.Unlock()
	return f
}

// Func adds a rule asked before the scripted answers, newest first.
func (f *Fake) Func(fn Func) *Fake {
	f.mu.Lock()
	f.funcs = append([]Func{fn}, f.funcs...)
	f.mu.Unlock()
	return f
}

// Container seeds a container with labels.
func (f *Fake) Container(name string, labels map[string]string) *Fake {
	f.mu.Lock()
	f.containers[name] = copyMap(labels)
	f.mu.Unlock()
	return f
}

// Running seeds a running container of image with labels.
func (f *Fake) Running(name, image string, labels map[string]string) *Fake {
	f.mu.Lock()
	f.containers[name] = copyMap(labels)
	f.images[name] = image
	f.states[name] = "running"
	f.mu.Unlock()
	return f
}

// Volume seeds a volume with labels.
func (f *Fake) Volume(name string, labels map[string]string) *Fake {
	f.mu.Lock()
	f.volumes[name] = copyMap(labels)
	f.mu.Unlock()
	return f
}

// VolumeAt is Volume for one that names a directory of the host.
func (f *Fake) VolumeAt(name, directory string, labels map[string]string) *Fake {
	f.Volume(name, labels)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.volumeOpts[name] = map[string]string{"device": directory}
	return f
}

// DropVolume removes a volume as docker does behind the runner's back.
func (f *Fake) DropVolume(name string) *Fake {
	f.mu.Lock()
	delete(f.volumes, name)
	delete(f.volumeOpts, name)
	f.mu.Unlock()
	return f
}

// VolumeMade tells one volume from a later one of the same name, as docker's
// CreatedAt does: the number of the create that made it, 0 for a seeded one.
func (f *Fake) VolumeMade(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.volumeMade[name]
}

// Containers is the containers now, by name, with their labels.
func (f *Fake) Containers() map[string]map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]map[string]string{}
	for k, v := range f.containers {
		out[k] = copyMap(v)
	}
	return out
}

// Volumes is the volumes now, by name, with their labels.
func (f *Fake) Volumes() map[string]map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]map[string]string{}
	for k, v := range f.volumes {
		out[k] = copyMap(v)
	}
	return out
}

// VolumeNames is the volumes' names, sorted.
func (f *Fake) VolumeNames() []string {
	v := f.Volumes()
	out := make([]string, 0, len(v))
	for k := range v {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Calls is every call, each without the binary.
func (f *Fake) Calls() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([][]string, len(f.calls))
	for i, c := range f.calls {
		out[i] = append([]string(nil), c...)
	}
	return out
}

// CallsOf is the calls whose first argument is verb (a leading --config <dir> skipped).
func (f *Fake) CallsOf(verb string) [][]string {
	var out [][]string
	for _, c := range f.Calls() {
		c = WithoutConfig(c)
		if len(c) > 0 && c[0] == verb {
			out = append(out, c)
		}
	}
	return out
}

// Joined is every call as one space-joined line, for contains-style assertions.
func (f *Fake) Joined() []string {
	var out []string
	for _, c := range f.Calls() {
		out = append(out, strings.Join(c, " "))
	}
	return out
}

// Reset forgets the recorded calls.
func (f *Fake) Reset() {
	f.mu.Lock()
	f.calls = nil
	f.mu.Unlock()
}

// WithoutConfig is call without a leading --config <dir>.
func WithoutConfig(call []string) []string {
	if len(call) >= 2 && call[0] == "--config" {
		return call[2:]
	}
	return call
}

// Key is the answer key of args (without the binary).
func Key(args []string) string {
	args = WithoutConfig(args)
	if len(args) == 0 {
		return ""
	}
	key := args[0]
	switch args[0] {
	case "image", "network", "volume":
		if len(args) > 1 {
			key = args[0] + "-" + args[1]
		}
	case "run":
		if len(args) > 1 && args[1] == "--rm" {
			key = "run-rm"
		}
	}
	return key
}

// Run is the fake's runner.RunSeparateFunc.
func (f *Fake) Run(ctx context.Context, argv []string, deadline time.Duration) docker.Separated {
	args := append([]string(nil), argv[1:]...)
	f.mu.Lock()
	f.calls = append(f.calls, args)
	started := f.started
	funcs := append([]Func(nil), f.funcs...)
	f.mu.Unlock()
	if started != nil {
		started(args)
	}
	plain := WithoutConfig(args)
	key := Key(args)
	obj := ""
	if len(plain) > 0 {
		obj = Safe(plain[len(plain)-1])
	}
	f.mu.Lock()
	h, hung := f.hangs[key+"+"+obj]
	if !hung {
		h, hung = f.hangs[key]
	}
	f.mu.Unlock()
	if hung {
		wait := h.d
		timedOut := deadline > 0 && h.d >= deadline
		if timedOut {
			wait = deadline
		}
		t := time.NewTimer(wait)
		select {
		case <-t.C:
		case <-h.ended:
			t.Stop()
			timedOut = false
		case <-ctx.Done():
			t.Stop()
			return docker.Separated{ExitCode: -1, TimedOut: true}
		}
		if timedOut {
			return docker.Separated{ExitCode: -1, TimedOut: true}
		}
	}
	for _, fn := range funcs {
		if a, ok := fn(args); ok {
			return separated(a)
		}
	}
	if a, ok := f.scripted(key, obj); ok {
		return separated(a)
	}
	return separated(f.model(plain))
}

func (f *Fake) scripted(key, obj string) (Answer, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if a, ok := f.answers[key+"+"+obj]; ok {
		return a, true
	}
	if a, ok := f.answers[key]; ok {
		return a, true
	}
	if key == "run-rm" {
		if a, ok := f.answers["run+"+obj]; ok {
			return a, true
		}
		if a, ok := f.answers["run"]; ok {
			return a, true
		}
	}
	return Answer{}, false
}

func separated(a Answer) docker.Separated {
	return docker.Separated{ExitCode: a.Code, Stdout: a.Out, StderrTail: a.Err}
}

func (f *Fake) model(args []string) Answer {
	if len(args) == 0 {
		return Answer{}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	last := args[len(args)-1]
	switch args[0] {
	case "run":
		if len(args) > 1 && args[1] == "--rm" {
			return Answer{}
		}
		name := ""
		for i, a := range args[1:] {
			if a == "--name" && i+2 < len(args) {
				name = args[i+2]
			}
			if strings.HasPrefix(a, "--name=") {
				name = strings.TrimPrefix(a, "--name=")
			}
		}
		if name == "" {
			f.seq++
			name = "fake-" + itoa(f.seq)
		}
		if _, taken := f.containers[name]; taken {
			return Answer{Code: 125, Err: "docker: Error response from daemon: Conflict. The container name \"/" + name + "\" is already in use.\n"}
		}
		f.containers[name] = labelsOf(args[1:])
		image, rest := imageOf(args[1:])
		f.images[name] = image
		f.args[name] = rest
		f.states[name] = "exited"
		if len(args) > 1 && args[1] == "-d" {
			f.states[name] = "running"
		}
		return Answer{Out: name + "\n"}
	case "inspect":
		return f.inspect(args[1:])
	case "exec":
		if len(args) < 2 {
			return Answer{}
		}
		return f.exec(args[1], args[2:])
	case "ps":
		return Answer{Out: lines(list(f.containers, args[1:]))}
	case "rm":
		code, errs := 0, ""
		for _, a := range args[1:] {
			if strings.HasPrefix(a, "-") {
				continue
			}
			if _, ok := f.containers[a]; ok {
				delete(f.containers, a)
				delete(f.images, a)
				delete(f.states, a)
				delete(f.args, a)
				delete(f.procs, a)
			} else {
				errs += "Error response from daemon: No such container: " + a + "\n"
				code = 1
			}
		}
		return Answer{Code: code, Err: errs}
	case "volume":
		if len(args) < 2 {
			return Answer{}
		}
		switch args[1] {
		case "create":
			if _, ok := f.volumes[last]; !ok {
				f.volumes[last] = labelsOf(args[2:])
				f.volumeOpts[last] = optionsOf(args[2:])
				f.seq++
				f.volumeMade[last] = f.seq
			}
			return Answer{Out: last + "\n"}
		case "ls":
			return Answer{Out: lines(list(f.volumes, args[2:]))}
		case "inspect":
			if _, ok := f.volumes[last]; !ok {
				return Answer{Code: 1, Err: "Error response from daemon: get " + last + ": no such volume\n"}
			}
			if len(args) > 3 && strings.Contains(args[3], `"device"`) {
				return Answer{Out: f.volumeOpts[last]["device"] + "\n"}
			}
			return Answer{Out: last + "\n"}
		case "rm":
			code, errs := 0, ""
			for _, a := range args[2:] {
				if strings.HasPrefix(a, "-") {
					continue
				}
				if _, ok := f.volumes[a]; ok {
					delete(f.volumes, a)
				} else {
					errs += "Error response from daemon: get " + a + ": no such volume\n"
					code = 1
				}
			}
			return Answer{Code: code, Err: errs}
		}
	}
	return Answer{}
}

// noSuch is docker's answer for a container it does not have, when Modelled.
func (f *Fake) noSuch(ref string) (Answer, bool) {
	if _, ok := f.containers[ref]; ok {
		return Answer{}, false
	}
	if !f.modelled {
		return Answer{}, true
	}
	return Answer{Code: 1, Err: "Error response from daemon: No such container: " + ref + "\n"}, true
}

// inspect is [--type container] [--format F] <ref>, F rendered over the container.
func (f *Fake) inspect(args []string) Answer {
	format := ""
	for i := 0; i < len(args)-1; i++ {
		if args[i] == "--format" || args[i] == "-f" {
			format = args[i+1]
			i++
		}
	}
	ref := args[len(args)-1]
	if a, done := f.noSuch(ref); done {
		if a.Code != 0 {
			a.Err = "Error: No such object: " + ref + "\n"
		}
		return a
	}
	if format == "" {
		return Answer{}
	}
	t, err := template.New("").Funcs(template.FuncMap{"json": func(v any) (string, error) {
		b, err := json.Marshal(v)
		return string(b), err
	}}).Parse(format)
	if err != nil {
		return Answer{Code: 1, Err: "template parsing error: " + err.Error() + "\n"}
	}
	args0 := f.args[ref]
	if args0 == nil {
		args0 = []string{}
	}
	data := map[string]any{
		"Name":   "/" + ref,
		"Args":   args0,
		"State":  map[string]any{"Status": f.states[ref]},
		"Config": map[string]any{"Image": f.images[ref], "Labels": copyMap(f.containers[ref])},
	}
	var out strings.Builder
	if err := t.Execute(&out, data); err != nil {
		return Answer{Code: 1, Err: "template: " + err.Error() + "\n"}
	}
	return Answer{Out: out.String() + "\n"}
}

// exec runs nothing: docker's refusal for a container that does not run,
// busybox ps's table of the processes Processes gave it for `ps -o pid,args`,
// else silence.
func (f *Fake) exec(ref string, command []string) Answer {
	if a, done := f.noSuch(ref); done {
		return a
	}
	if s := f.states[ref]; s != "" && s != "running" {
		return Answer{Code: 1, Err: "Error response from daemon: container " + ref + " is not running\n"}
	}
	if len(command) != 3 || command[0] != "ps" || command[1] != "-o" || command[2] != "pid,args" {
		return Answer{}
	}
	out := "PID   COMMAND\n"
	for i, p := range f.procs[ref] {
		out += itoa(4000+i) + "  " + p + "\n"
	}
	return Answer{Out: out}
}

// imageOf is a run's image and the arguments after it: the first word that
// is no option and no option's value.
func imageOf(args []string) (string, []string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-d" || a == "--rm" || a == "-i" || a == "-t" || a == "-it" || a == "--init" ||
			a == "--privileged" || a == "--read-only":
		case strings.HasPrefix(a, "-") && strings.Contains(a, "="):
		case strings.HasPrefix(a, "-"):
			i++
		default:
			return a, append([]string(nil), args[i+1:]...)
		}
	}
	return "", nil
}

// optionsOf is a volume create's --driver (as "driver") and its --opt k=v.
func optionsOf(args []string) map[string]string {
	out := map[string]string{}
	for i := 0; i+1 < len(args); i++ {
		switch args[i] {
		case "--driver", "-d":
			out["driver"] = args[i+1]
			i++
		case "--opt", "-o":
			k, v, _ := strings.Cut(args[i+1], "=")
			out[k] = v
			i++
		}
	}
	return out
}

func labelsOf(args []string) map[string]string {
	out := map[string]string{}
	for i := 0; i < len(args); i++ {
		a := args[i]
		var kv string
		switch {
		case (a == "--label" || a == "-l") && i+1 < len(args):
			kv = args[i+1]
			i++
		case strings.HasPrefix(a, "--label="):
			kv = strings.TrimPrefix(a, "--label=")
		default:
			continue
		}
		k, v, _ := strings.Cut(kv, "=")
		out[k] = v
	}
	return out
}

func list(store map[string]map[string]string, args []string) []string {
	var filters []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case (a == "--filter" || a == "-f") && i+1 < len(args):
			filters = append(filters, args[i+1])
			i++
		case strings.HasPrefix(a, "--filter="):
			filters = append(filters, strings.TrimPrefix(a, "--filter="))
		}
	}
	var out []string
	for name, labels := range store {
		if matches(labels, filters) {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

func matches(labels map[string]string, filters []string) bool {
	for _, flt := range filters {
		if !strings.HasPrefix(flt, "label=") {
			return false
		}
		kv := strings.TrimPrefix(flt, "label=")
		k, v, withValue := strings.Cut(kv, "=")
		got, ok := labels[k]
		if !ok || (withValue && got != v) {
			return false
		}
	}
	return true
}

func lines(names []string) string {
	if len(names) == 0 {
		return ""
	}
	return strings.Join(names, "\n") + "\n"
}

func copyMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}
