package settings

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func env(kv ...string) Env {
	m := map[string]string{}
	for i := 0; i+1 < len(kv); i += 2 {
		m["QITS_SYSTEM_RUNNER_"+kv[i]] = kv[i+1]
	}
	return MapEnv(m)
}

func base(kv ...string) Env {
	return env(append([]string{"URL", "https://qits.example.com/", "ID", "target-1"}, kv...)...)
}

func refused(t *testing.T, e Env, want string) {
	t.Helper()
	_, err := Parse(e)
	if err == nil || err.Error() != want {
		t.Fatalf("got %v, want %q", err, want)
	}
}

func TestNoUrlIsNamedByItsVariable(t *testing.T) {
	refused(t, env(), "QITS_SYSTEM_RUNNER_URL is not set")
	refused(t, env("URL", "  "), "QITS_SYSTEM_RUNNER_URL is not set")
}

func TestAUrlThatIsNotHttpIsRefused(t *testing.T) {
	refused(t, env("URL", "ftp://x"), "QITS_SYSTEM_RUNNER_URL is not an http(s) url: 'ftp://x'")
}

func TestAnIdIsRequiredAndInTheLabelCharset(t *testing.T) {
	refused(t, env("URL", "https://x"), "QITS_SYSTEM_RUNNER_ID is not set")
	refused(t, env("URL", "https://x", "ID", "-bad"), "QITS_SYSTEM_RUNNER_ID is not a runner id: '-bad'")
	refused(t, env("URL", "https://x", "ID", strings.Repeat("a", 129)), "QITS_SYSTEM_RUNNER_ID is not a runner id: '"+strings.Repeat("a", 129)+"'")
}

func TestANonNumericSlotCountOrTimeoutNamesItsVariable(t *testing.T) {
	refused(t, base("SLOTS", "two"), "QITS_SYSTEM_RUNNER_SLOTS is not a positive whole number: 'two'")
	refused(t, base("SLOTS", "0"), "QITS_SYSTEM_RUNNER_SLOTS is not a positive whole number: '0'")
	refused(t, base("DOCKER_TIMEOUT", "-5"), "QITS_SYSTEM_RUNNER_DOCKER_TIMEOUT is not a positive whole number: '-5'")
	refused(t, base("PULL_TIMEOUT", "soon"), "QITS_SYSTEM_RUNNER_PULL_TIMEOUT is not a positive whole number: 'soon'")
	refused(t, base("SELF_UPDATE", "maybe"), "QITS_SYSTEM_RUNNER_SELF_UPDATE is not true or false: 'maybe'")
}

func TestTheDefaultsAreTheDocumentedOnes(t *testing.T) {
	s, err := Parse(base())
	if err != nil {
		t.Fatal(err)
	}
	if s.URL != "https://qits.example.com" || s.RunnerID != "target-1" || s.StateDir != "/var/lib/qits-system-runner" ||
		s.Slots != 1 || s.DockerBinary != "docker" || s.DockerTimeout != 120*time.Second || s.PullTimeout != 1800*time.Second ||
		s.RolloverTimeout != 180*time.Second || !s.SelfUpdate || s.RegistrationToken != "" {
		t.Fatalf("%+v", s)
	}
	if s.Timing != DefaultTiming() || s.Timing.Heartbeat != 10*time.Second || s.Timing.MaxBackoff != 30*time.Second ||
		s.Timing.DialTimeout != 10*time.Second {
		t.Fatalf("%+v", s.Timing)
	}
}

func TestATimeoutMayCarryItsUnit(t *testing.T) {
	s, err := Parse(base("DOCKER_TIMEOUT", "45s", "PULL_TIMEOUT", "600S", "ROLLOVER_TIMEOUT", " 90 "))
	if err != nil || s.DockerTimeout != 45*time.Second || s.PullTimeout != 600*time.Second || s.RolloverTimeout != 90*time.Second {
		t.Fatal(s, err)
	}
}

func TestTheTelemetryUrlIsTheHostsSiblingUnlessSetAndOffWhenSetEmpty(t *testing.T) {
	s, _ := Parse(base())
	if s.TelemetryURL != "https://observability.example.com/observability/api/otel" {
		t.Fatal(s.TelemetryURL)
	}
	s, _ = Parse(base("TELEMETRY_URL", ""))
	if s.TelemetryURL != "" {
		t.Fatal("set empty is off")
	}
	s, _ = Parse(base("TELEMETRY_URL", "http://otel:4318/"))
	if s.TelemetryURL != "http://otel:4318" {
		t.Fatal(s.TelemetryURL)
	}
	refused(t, base("TELEMETRY_URL", "otel"), "QITS_SYSTEM_RUNNER_TELEMETRY_URL is not an http(s) url: 'otel'")
	for host, want := range map[string]string{
		"http://localhost:8080":       "",
		"http://10.0.0.1:8080":        "",
		"HTTP://Qits.Dev.Internal:81": "http://observability.dev.internal:81/observability/api/otel",
	} {
		got, _ := DeriveTelemetryURL(nil, host)
		if got != want {
			t.Fatalf("%s: %q", host, got)
		}
	}
}

func TestSelfUpdateParsesTrueOrFalse(t *testing.T) {
	for v, want := range map[string]bool{"true": true, "1": true, "FALSE": false, "0": false, "": true} {
		s, err := Parse(base("SELF_UPDATE", v))
		if err != nil || s.SelfUpdate != want {
			t.Fatalf("%q: %v %v", v, s.SelfUpdate, err)
		}
	}
}

func TestOnlyAnExplicitOneOrTrueAsksForTheVersion(t *testing.T) {
	for v, want := range map[string]bool{"1": true, " true ": true, "TRUE": true, "0": false, "yes": false, "": false} {
		if PrintsVersion(v) != want {
			t.Fatal(v)
		}
	}
}

func runnerOf(t *testing.T, kv ...string) (Runner, error) {
	t.Helper()
	dir := t.TempDir()
	e := base(append([]string{"STATE_DIR", dir}, kv...)...)
	s, err := Parse(e)
	if err != nil {
		t.Fatal(err)
	}
	return ParseRunner(s, e, nil)
}

func TestTheRunnersOwnDefaults(t *testing.T) {
	r, err := runnerOf(t)
	if err != nil {
		t.Fatal(err)
	}
	if r.Buildkit.Image != "moby/buildkit:v0.33.0" || r.Cgroup.HostCgroup != "/qits/host-cgroup" || r.Cgroup.Vmstat != "/proc/vmstat" ||
		r.KernelLog.Device != "/dev/kmsg" || r.PullReserve != DefaultReserve || r.HostCleanup != DefaultHostCleanup ||
		!r.ClaudeHandover || r.Volumes != (ExternalVolumes{}) {
		t.Fatalf("%+v", r)
	}
	if r.Cgroup.Meminfo() != "/proc/meminfo" || r.Cgroup.PressureMemory() != "/proc/pressure/memory" ||
		r.Cgroup.Pressure("cpu") != "/proc/pressure/cpu" || r.Cgroup.Pressure("io") != "/proc/pressure/io" {
		t.Fatal(r.Cgroup)
	}
}

func TestAnEmptyKmsgIsOff(t *testing.T) {
	r, _ := runnerOf(t, "KMSG", "")
	if r.KernelLog.Device != "" {
		t.Fatal(r.KernelLog)
	}
}

func TestBuildkitSettingsAreChecked(t *testing.T) {
	for _, c := range [][]string{
		{"BUILDKIT_IMAGE", "bad image"}, {"BUILDKIT_MAX_PARALLELISM", "0"}, {"BUILDER_CONCURRENT_BUILDS", "x"},
		{"BUILDKIT_HTTP_REGISTRIES", "ok:5000,bad/path"}, {"BUILDKIT_REGISTRY_MIRRORS", "docker.io"},
	} {
		if _, err := runnerOf(t, c...); err == nil {
			t.Fatalf("accepted %v", c)
		}
	}
	r, err := runnerOf(t, "BUILDKIT_HTTP_REGISTRIES", " a:5000 , ,b ", "BUILDKIT_REGISTRY_MIRRORS", "docker.io=mirror:5000/hub", "BUILDKIT_MAX_PARALLELISM", "4")
	if err != nil || len(r.Buildkit.HTTPRegistries) != 2 || r.Buildkit.RegistryMirrors[0] != "docker.io=mirror:5000/hub" || r.Buildkit.MaxParallelism != 4 {
		t.Fatal(r.Buildkit, err)
	}
}

func TestClaudeHandoverIsTrueOrFalse(t *testing.T) {
	r, _ := runnerOf(t, "CLAUDE_HANDOVER", "False")
	if r.ClaudeHandover {
		t.Fatal("false")
	}
	if _, err := runnerOf(t, "CLAUDE_HANDOVER", "1"); err == nil || err.Error() != "QITS_SYSTEM_RUNNER_CLAUDE_HANDOVER must be true or false, not 1" {
		t.Fatal(err)
	}
}

func TestAnUnreadableReserveOrCleanupSettingIsTheDefaultWithAWarning(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	e := base("STATE_DIR", t.TempDir(), "PULL_RESERVE", "lots", "GC_BUSY_IMAGE_SIZE", "big", "GC_REMOVAL_PAUSE", "PT30S", "DISK_USAGE_BACKOFF", "7200")
	s, _ := Parse(e)
	r, err := ParseRunner(s, e, log)
	if err != nil || r.PullReserve != DefaultReserve || r.HostCleanup.BusyImageBytes != 1_000_000_000 ||
		r.HostCleanup.RemovalPause != 30*time.Second || r.HostCleanup.DiskUsageBackoff != 2*time.Hour {
		t.Fatal(r, err)
	}
	if !strings.Contains(buf.String(), "PULL_RESERVE=lots") || !strings.Contains(buf.String(), "GC_BUSY_IMAGE_SIZE=big") {
		t.Fatal(buf.String())
	}
}

func TestTheReserveAndSizeReaders(t *testing.T) {
	if r, ok := ReadReserve("10GiB, 5%"); !ok || r.Bytes != 10*GiB || r.Percent != 5 {
		t.Fatal(r)
	}
	if _, ok := ReadReserve("101%"); ok {
		t.Fatal("over 100%")
	}
	if r, _ := ReadReserve("0"); !r.Off() {
		t.Fatal("off")
	}
	if n, ok := CleanupSize("1.5 GiB"); !ok || n != 1610612736 {
		t.Fatal(n)
	}
	if d, ok := CleanupDuration("P1DT2H"); !ok || d != 26*time.Hour {
		t.Fatal(d)
	}
	if _, ok := CleanupDuration("-PT1S"); ok {
		t.Fatal("negative")
	}
}

// --- the node-volume record (qits-2088) ---------------------------------------------------------

func TestASetVolumeWinsAndIsRecordedAndAnUnsetOneMeansTheRecord(t *testing.T) {
	dir := t.TempDir()
	e := base("STATE_DIR", dir, "CREDENTIAL_VOLUME", "qits_shared_dot_claude", "M2_VOLUME", "qits_shared_m2")
	s, _ := Parse(e)
	v, err := ResolveVolumes(s, e, nil)
	if err != nil || v.Credential != "qits_shared_dot_claude" || v.M2 != "qits_shared_m2" || v.Pnpm != "" {
		t.Fatal(v, err)
	}
	text, _ := os.ReadFile(filepath.Join(dir, NodeVolumesFile))
	if string(text) != "{\n  \"credential\" : \"qits_shared_dot_claude\",\n  \"m2\" : \"qits_shared_m2\",\n  \"pnpm\" : null\n}\n" {
		t.Fatalf("%q", text)
	}
	// A reinstall's line carries none of the three: the record answers.
	e = base("STATE_DIR", dir, "M2_VOLUME", "-")
	v, err = ResolveVolumes(s, e, nil)
	if err != nil || v.Credential != "qits_shared_dot_claude" || v.M2 != "" {
		t.Fatal(v, err)
	}
}

func TestABadNameOrAnUnreadableRecordRefusesTheStart(t *testing.T) {
	dir := t.TempDir()
	e := base("STATE_DIR", dir, "PNPM_VOLUME", "bad name")
	s, _ := Parse(e)
	if _, err := ResolveVolumes(s, e, nil); err == nil || !strings.Contains(err.Error(), "QITS_SYSTEM_RUNNER_PNPM_VOLUME is not a docker volume name") {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dir, NodeVolumesFile), []byte(`{"m2": 7}`), 0o644)
	e = base("STATE_DIR", dir)
	if _, err := ResolveVolumes(s, e, nil); err == nil || !strings.Contains(err.Error(), "is neither a docker volume name nor null") {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dir, NodeVolumesFile), []byte(`[`), 0o644)
	if _, err := ResolveVolumes(s, e, nil); err == nil || !strings.Contains(err.Error(), "is not a usable node-volume record") {
		t.Fatal(err)
	}
}
