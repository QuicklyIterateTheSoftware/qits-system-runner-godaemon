package signin

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"qits.wohlben.eu/qits-integrations-golib/docker"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/leases/volumes"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/runner"
)

// FirstRun writes the keys Claude Code asks a person about on its first
// interactive start (onboarding, the trust dialog for /workspace, the
// upsells, the theme) into the credential volume, so a lease's agent starts
// straight into work. Java: ClaudeFirstRun.
//
// Only an absent key is written (absent or null), and a flag also where it
// reads false; a value somebody set is never overwritten. FirstRunKeys is the
// one definition of the set; FirstRunScript, which checks and merges it, is
// generated from it and runs in the probe image (bash, jq, claude) as `docker
// run --rm --name <first-run>-<suffix> --label <owner> --user 1000
// --entrypoint bash -v <credential>:/claude-home … <image> -c <script>
// qits-first-run check|apply`.
//
// The files are read from CLAUDE_CONFIG_DIR, never a baked-in path: a run of
// the script where it is unset refuses rather than merge into somebody's own
// config.
//
// The helper has a name of its own per call and the owner label (qits-4386):
// the housekeeping spares a container of no lease for StrayAfter, far beyond
// the probe's deadline, so an estate arriving mid-merge never removes it.
type FirstRun struct {
	docker  *runner.Docker
	helpers *volumes.Helpers
	volumes *volumes.Volumes
	name    string

	mu sync.Mutex
	// flight is the ensure under way, which a caller for the same image joins.
	flight *firstRunFlight
}

type firstRunFlight struct {
	image  string
	done   chan struct{}
	result runner.DockerResult
}

// FallbackVersion is lastOnboardingVersion when claude --version answers nothing usable.
const FallbackVersion = "2.1.283"

const (
	firstRunConfigName   = ".claude.json"
	firstRunSettingsName = "settings.json"
	// FirstRunConfig and FirstRunSettings are the two files, as the container sees them.
	FirstRunConfig   = ClaudeConfigDir + "/" + firstRunConfigName
	FirstRunSettings = ClaudeConfigDir + "/" + firstRunSettingsName
	// FirstRunScriptName is what the script is called as ($0): only for its own error lines.
	FirstRunScriptName = "qits-first-run"
	FirstRunCheck      = "check"
	FirstRunApply      = "apply"
)

// cliVersion is lastOnboardingVersion's value: the CLI's own version, read in the container.
type cliVersion struct{}

// FirstRunKey is one first-run key: its file, its path in that file's
// object, and its value (a bool, an int, a string or the CLI's version).
type FirstRunKey struct {
	File  string
	Path  []string
	Value any
}

// FirstRunKeys is the set, and the only place it is spelled.
var FirstRunKeys = []FirstRunKey{
	{FirstRunConfig, []string{"hasCompletedOnboarding"}, true},
	{FirstRunConfig, []string{"lastOnboardingVersion"}, cliVersion{}},
	{FirstRunConfig, []string{"remoteDialogSeen"}, true},
	{FirstRunConfig, []string{"fullscreenUpsellSeenCount"}, 3},
	{FirstRunConfig, []string{"passesUpsellSeenCount"}, 3},
	{FirstRunConfig, []string{"hasSeenAutoModeEntryWarning"}, true},
	{FirstRunConfig, []string{"hasSeenTasksHint"}, true},
	{FirstRunConfig, []string{"projects", "/workspace", "hasTrustDialogAccepted"}, true},
	{FirstRunSettings, []string{"skipDangerousModePermissionPrompt"}, true},
	{FirstRunSettings, []string{"tui"}, "fullscreen"},
	{FirstRunSettings, []string{"theme"}, "dark"},
}

// FirstRunScript: check exits 0 exactly when every key is present in both
// files; apply merges the missing ones, then checks again.
var FirstRunScript = firstRunScript()

// NewFirstRun is the first-run keys of v's credential volume, every run under
// d's deadline, helpers named after name (qits-system-runner-first-run-<id8>).
func NewFirstRun(d *runner.Docker, helpers *volumes.Helpers, v *volumes.Volumes, name string) *FirstRun {
	return &FirstRun{docker: d, helpers: helpers, volumes: v, name: name}
}

// Ensure makes sure every key is there: checked, and merged when one is
// missing. It answers the run that decided: the check when it passed, else
// the merge (whose own check closes it); OK when every key is now present.
// One ensure at a time, since two merges write the same files: a caller for
// the image of the ensure under way gets that one's answer rather than
// running its own.
func (f *FirstRun) Ensure(ctx context.Context, image string) runner.DockerResult {
	for {
		f.mu.Lock()
		running := f.flight
		if running == nil {
			mine := &firstRunFlight{image: image, done: make(chan struct{})}
			f.flight = mine
			f.mu.Unlock()
			mine.result = f.ensure(ctx, image)
			f.mu.Lock()
			f.flight = nil
			f.mu.Unlock()
			close(mine.done)
			return mine.result
		}
		f.mu.Unlock()
		select {
		case <-running.done:
			if running.image == image {
				return running.result
			}
		case <-ctx.Done():
			return runner.DockerResult{ExitCode: -1, Stderr: "the first-run keys were not written: " + ctx.Err().Error()}
		}
	}
}

func (f *FirstRun) ensure(ctx context.Context, image string) runner.DockerResult {
	checked := f.run(ctx, image, FirstRunCheck)
	if checked.OK() {
		return checked
	}
	return f.run(ctx, image, FirstRunApply)
}

func (f *FirstRun) run(ctx context.Context, image, mode string) runner.DockerResult {
	spec, err := f.Spec(image, mode)
	if err != nil {
		return runner.DockerResult{ExitCode: -1, Stderr: err.Error()}
	}
	return f.helpers.Run(ctx, spec, f.docker.Deadline)
}

// Spec is the docker run for mode, FirstRunCheck or FirstRunApply.
func (f *FirstRun) Spec(image, mode string) (docker.HostRunSpec, error) {
	if strings.TrimSpace(image) == "" {
		return docker.HostRunSpec{}, fmt.Errorf("%s", NoImage)
	}
	return f.helpers.Removed(image, f.helpers.Name(f.name)).
		User(ProbeUser).
		Entrypoint("bash").
		Volume(f.volumes.Credential()+":"+ClaudeHome).
		Env("HOME", ClaudeHome).
		Env("CLAUDE_CONFIG_DIR", ClaudeConfigDir).
		Args("-c", FirstRunScript, FirstRunScriptName, mode).
		Build(), nil
}

// --- the script --------------------------------------------------------------------------------

func firstRunScript() string {
	return strings.Join([]string{
		`set -u`,
		`dir="${CLAUDE_CONFIG_DIR:?CLAUDE_CONFIG_DIR is not set}"`,
		`config="$dir/` + firstRunConfigName + `"`,
		`settings="$dir/` + firstRunSettingsName + `"`,
		`present() {`,
		`  jq -e '` + CheckProgram(FirstRunConfig) + `' "$config" >/dev/null 2>&1 &&`,
		`  jq -e '` + CheckProgram(FirstRunSettings) + `' "$settings" >/dev/null 2>&1`,
		`}`,
		`merge() {`,
		`  file="$1" mode="$2" program="$3"`,
		`  if [ -s "$file" ]; then`,
		`    merged=$(jq --arg v "$version" "$program" "$file") \`,
		`      || { echo "$0: $file is not JSON jq can read; left as it is" >&2; return 1; }`,
		`  else`,
		`    merged=$(printf '{}' | jq --arg v "$version" "$program") || return 1`,
		`  fi`,
		`  if [ ! -e "$file" ]; then`,
		`    (umask 077 && : > "$file") && chmod "$mode" "$file" || return 1`,
		`  fi`,
		`  printf '%s\n' "$merged" > "$file"`,
		`}`,
		`if [ "${1:-}" = ` + FirstRunCheck + ` ]; then present; exit $?; fi`,
		`mkdir -p "$(dirname "$config")" || exit 1`,
		`version=$(claude --version 2>/dev/null | awk 'NR == 1 { print $1 }')`,
		`case "$version" in [0-9]*) ;; *) version=` + FallbackVersion + ` ;; esac`,
		`merge "$config" 600 '` + MergeProgram(FirstRunConfig) + `' || exit 1`,
		`merge "$settings" 644 '` + MergeProgram(FirstRunSettings) + `' || exit 1`,
		`present || {`,
		`  echo "$0: the first-run keys are still missing after the merge" >&2; exit 1`,
		`}`,
		``,
	}, "\n")
}

// CheckProgram is [(getpath(p1) <set>), …] | all: true exactly when every key
// of file is set. A flag whose value is true is set only when it reads true:
// false is the very question it answers left open.
func CheckProgram(file string) string {
	var parts []string
	for _, k := range keysOf(file) {
		test := "!= null"
		if isFlag(k) {
			test = "== true"
		}
		parts = append(parts, "(getpath("+keyPath(k)+") "+test+")")
	}
	return "[" + strings.Join(parts, ", ") + "] | all"
}

// MergeProgram sets each key of file where it is absent or null, and each
// flag where it reads false too; every other value is left as it is.
func MergeProgram(file string) string {
	var parts []string
	for _, k := range keysOf(file) {
		parts = append(parts, "["+keyPath(k)+", "+literal(k.Value)+"]")
	}
	return "reduce (" + strings.Join(parts, ", ") + ") as [$p, $x]" +
		" (.; if getpath($p) == null or ($x == true and getpath($p) == false)" +
		" then setpath($p; $x) else . end)"
}

func isFlag(k FirstRunKey) bool { v, ok := k.Value.(bool); return ok && v }

func keysOf(file string) []FirstRunKey {
	var out []FirstRunKey
	for _, k := range FirstRunKeys {
		if k.File == file {
			out = append(out, k)
		}
	}
	return out
}

func keyPath(k FirstRunKey) string {
	quoted := make([]string, len(k.Path))
	for i, p := range k.Path {
		quoted[i] = quotedKey(p)
	}
	return "[" + strings.Join(quoted, ",") + "]"
}

func literal(value any) string {
	switch v := value.(type) {
	case cliVersion:
		return "$v"
	case bool:
		return strconv.FormatBool(v)
	case int:
		return strconv.Itoa(v)
	case string:
		return quotedKey(v)
	}
	panic(fmt.Sprintf("not a first-run value: %v", value))
}

// quotedKey is a JSON string; the set holds no quote, backslash or apostrophe, and the script needs none.
func quotedKey(s string) string {
	if strings.ContainsAny(s, `"\'`) {
		panic("a first-run key may not spell " + s)
	}
	return `"` + s + `"`
}
