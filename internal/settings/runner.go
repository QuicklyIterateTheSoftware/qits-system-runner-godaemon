package settings

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
	"qits.wohlben.eu/qits-system-runner-godaemon/internal/statefile"
)

// The target runner's own variable names, below identity.EnvPrefix.
const (
	CredentialVolume        = "CREDENTIAL_VOLUME"
	M2Volume                = "M2_VOLUME"
	PnpmVolume              = "PNPM_VOLUME"
	BuildkitImage           = "BUILDKIT_IMAGE"
	BuildkitMaxParallelism  = "BUILDKIT_MAX_PARALLELISM"
	BuilderConcurrentBuilds = "BUILDER_CONCURRENT_BUILDS"
	BuildkitHTTPRegistries  = "BUILDKIT_HTTP_REGISTRIES"
	BuildkitRegistryMirrors = "BUILDKIT_REGISTRY_MIRRORS"
	HostCgroup              = "HOST_CGROUP"
	Vmstat                  = "VMSTAT"
	Kmsg                    = "KMSG"
	PullReserve             = "PULL_RESERVE"
	GCBusyImageSize         = "GC_BUSY_IMAGE_SIZE"
	GCRemovalPause          = "GC_REMOVAL_PAUSE"
	DiskUsageBackoff        = "DISK_USAGE_BACKOFF"
	ClaudeHandover          = "CLAUDE_HANDOVER"

	// OwnVolume as a volume variable's value means the runner's own node volume.
	OwnVolume = "-"
	// NodeVolumesFile is the node-volume record below the state directory.
	NodeVolumesFile = "node-volumes.json"

	DefaultBuildkitImage = "moby/buildkit:v0.33.0"
	DefaultHostCgroup    = "/qits/host-cgroup"
	DefaultVmstat        = "/proc/vmstat"
	DefaultCPUOnline     = "/sys/devices/system/cpu/online"
	DefaultKmsg          = "/dev/kmsg"
	DefaultUptime        = "/proc/uptime"
	DefaultBootID        = "/proc/sys/kernel/random/boot_id"
	GiB                  = int64(1024 * 1024 * 1024)
)

// Runner is the target runner's own settings, read after Settings.
type Runner struct {
	Volumes     ExternalVolumes
	Buildkit    Buildkit
	Cgroup      Cgroup
	KernelLog   KernelLog
	PullReserve Reserve
	HostCleanup HostCleanup
	// ClaudeHandover is CLAUDE_HANDOVER, default true.
	ClaudeHandover bool
}

// ExternalVolumes is the operator-named node volumes; "" is the runner's own.
// Java: ExternalVolumes. Resolved through the node-volume record.
type ExternalVolumes struct {
	Credential string
	M2         string
	Pnpm       string
}

// VolumeSource is where a resolved volume came from, as the start's log line spells it.
type VolumeSource string

const (
	SourceEnv      VolumeSource = "env"
	SourceRecorded VolumeSource = "recorded"
	SourceOwn      VolumeSource = "own"
)

// Buildkit is the build plane's settings. Java: BuildkitSettings (parse only;
// the budget arithmetic is the buildplane area's).
type Buildkit struct {
	Image string
	// MaxParallelism and ConcurrentBuilds are 0 when unset.
	MaxParallelism   int
	ConcurrentBuilds int
	HTTPRegistries   []string
	RegistryMirrors  []string
}

// Cgroup is the memory sampler's paths. Java: CgroupSettings.
type Cgroup struct {
	HostCgroup string
	Vmstat     string
	CPUOnline  string
}

// Meminfo, PressureMemory and Loadavg sit beside vmstat.
func (c Cgroup) Meminfo() string        { return filepath.Join(filepath.Dir(c.Vmstat), "meminfo") }
func (c Cgroup) PressureMemory() string { return c.Pressure("memory") }

func (c Cgroup) Loadavg() string { return filepath.Join(filepath.Dir(c.Vmstat), "loadavg") }

// Pressure is the physical host's PSI file of resource: "memory", "cpu" or
// "io" (qits-4386), beside vmstat, since /proc/pressure is not namespaced.
// Java: CgroupSettings.pressure.
func (c Cgroup) Pressure(resource string) string {
	return filepath.Join(filepath.Dir(c.Vmstat), "pressure", resource)
}

// KernelLog is the kernel log reader's paths. Device "" is off (KMSG set empty).
// Java: KernelLogSettings.
type KernelLog struct {
	Device string
	Uptime string
	BootID string
}

// Reserve is the pull reserve: the larger of Bytes and Percent of the disk.
// Java: PullRoom.Reserve.
type Reserve struct {
	Bytes   int64
	Percent float64
}

// DefaultReserve is 20GiB,15%.
var DefaultReserve = Reserve{Bytes: 20 * GiB, Percent: 15}

// Of is the reserve on a disk of total bytes.
func (r Reserve) Of(total int64) int64 { return max(r.Bytes, int64(float64(total)*(r.Percent/100.0))) }

// Off reports a reserve of nothing.
func (r Reserve) Off() bool { return r.Bytes <= 0 && r.Percent <= 0 }

// HostCleanup is the host cleanup's settings. Java: HostCleanupSettings.
type HostCleanup struct {
	BusyImageBytes   int64
	RemovalPause     time.Duration
	DiskUsageBackoff time.Duration
}

// DefaultHostCleanup is 1GB, 10 s, 1 h.
var DefaultHostCleanup = HostCleanup{BusyImageBytes: 1_000_000_000, RemovalPause: 10 * time.Second, DiskUsageBackoff: time.Hour}

var (
	volumeName    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
	registry      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,252}(:[0-9]{1,5})?$`)
	mirrorTarget  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,252}(:[0-9]{1,5})?(/[A-Za-z0-9._-]+)*$`)
	imageRef      = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:/@+-]{0,511}$`)
	cleanupSize   = regexp.MustCompile(`^([0-9]+(?:\.[0-9]+)?)\s*(b|kb|mb|gb|tb|kib|mib|gib|tib)?$`)
	reserveBytes  = regexp.MustCompile(`^(\d+(?:\.\d+)?)\s*(b|k|kb|kib|m|mb|mib|g|gb|gib|t|tb|tib)?$`)
	reservePct    = regexp.MustCompile(`^(\d+(?:\.\d+)?)\s*%$`)
	isoDuration   = regexp.MustCompile(`^P(?:(\d+)D)?(?:T(?:(\d+)H)?(?:(\d+)M)?(?:(\d+(?:\.\d+)?)S)?)?$`)
	allDigitsOnly = regexp.MustCompile(`^[0-9]+$`)
)

// ParseRunner reads the target runner's own settings, resolving the node
// volumes against <stateDir>/node-volumes.json (and updating that record). log
// receives the WARN lines Java writes for an unreadable pull reserve or cleanup
// setting, and the INFO line naming each node volume's source.
func ParseRunner(s Settings, env Env, log *slog.Logger) (Runner, error) {
	r := Runner{}
	var err error
	if r.Volumes, err = ResolveVolumes(s, env, log); err != nil {
		return Runner{}, err
	}
	if r.Buildkit, err = parseBuildkit(env); err != nil {
		return Runner{}, err
	}
	r.Cgroup = Cgroup{
		HostCgroup: pathOr(env.get(HostCgroup), DefaultHostCgroup),
		Vmstat:     pathOr(env.get(Vmstat), DefaultVmstat),
		CPUOnline:  DefaultCPUOnline,
	}
	r.KernelLog = KernelLog{Device: DefaultKmsg, Uptime: DefaultUptime, BootID: DefaultBootID}
	if raw, set := env(identity.Env(Kmsg)); set {
		if blank(raw) {
			r.KernelLog.Device = ""
		} else {
			r.KernelLog.Device = strings.TrimSpace(raw)
		}
	}
	r.PullReserve = parseReserve(env, log)
	r.HostCleanup = parseHostCleanup(env, log)
	if r.ClaudeHandover, err = parseHandover(env); err != nil {
		return Runner{}, err
	}
	return r, nil
}

func pathOr(raw, fallback string) string {
	if blank(raw) {
		return fallback
	}
	return strings.TrimSpace(raw)
}

// VolumeName is raw, trimmed, when it is a docker volume name; source names it in the refusal.
func VolumeName(source, raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if len(name) > 128 || !volumeName.MatchString(name) {
		return "", invalid("%s is not a docker volume name ([A-Za-z0-9][A-Za-z0-9_.-]*): '%s'", source, name)
	}
	return name, nil
}

type choice struct {
	name   string
	source VolumeSource
}

// ResolveVolumes is Java's NodeVolumeRecord.resolve: a set variable wins and is
// recorded, "-" resets to the runner's own (recorded as null), unset or blank
// means what the record says, nothing recorded is the runner's own. A record
// that cannot be read, or holds a bad name, refuses the start. The file is
// rewritten only when the choice changed, atomically.
func ResolveVolumes(s Settings, env Env, log *slog.Logger) (ExternalVolumes, error) {
	file := filepath.Join(s.StateDir, NodeVolumesFile)
	keys := []struct{ variable, key string }{
		{CredentialVolume, "credential"}, {M2Volume, "m2"}, {PnpmVolume, "pnpm"},
	}
	set := make([]*choice, len(keys))
	for i, k := range keys {
		c, err := volumeVariable(env, k.variable)
		if err != nil {
			return ExternalVolumes{}, err
		}
		set[i] = c
	}
	recorded, err := ReadVolumeRecord(file)
	if err != nil {
		return ExternalVolumes{}, err
	}
	chosen := make([]choice, len(keys))
	for i, k := range keys {
		if set[i] != nil {
			chosen[i] = *set[i]
			continue
		}
		if name, ok := recorded[k.key]; ok && name != "" {
			chosen[i] = choice{name, SourceRecorded}
		} else {
			chosen[i] = choice{"", SourceOwn}
		}
	}
	v := ExternalVolumes{Credential: chosen[0].name, M2: chosen[1].name, Pnpm: chosen[2].name}
	if err := writeVolumeRecord(file, v); err != nil {
		return ExternalVolumes{}, err
	}
	if log != nil {
		shown := func(c choice, purpose string) string {
			if c.name != "" {
				return c.name
			}
			return identity.MustNodeName(s.RunnerID, purpose)
		}
		log.Info(fmt.Sprintf("%s's node volumes: credential %s (%s), m2 %s (%s), pnpm %s (%s)",
			identity.LogName,
			shown(chosen[0], "dot-claude"), chosen[0].source,
			shown(chosen[1], "m2"), chosen[1].source,
			shown(chosen[2], "pnpm"), chosen[2].source))
	}
	return v, nil
}

func volumeVariable(env Env, name string) (*choice, error) {
	raw := env.get(name)
	if blank(raw) {
		return nil, nil
	}
	if strings.TrimSpace(raw) == OwnVolume {
		return &choice{"", SourceOwn}, nil
	}
	v, err := VolumeName(identity.Env(name), raw)
	if err != nil {
		return nil, err
	}
	return &choice{v, SourceEnv}, nil
}

// ReadVolumeRecord is the record's keys, each a name or "" (null); none when
// the file does not exist.
func ReadVolumeRecord(file string) (map[string]string, error) {
	out := map[string]string{}
	b, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return out, nil
	}
	unusable := func(reason string) error {
		return invalid("%s is not a usable node-volume record (%s); fix it, or delete it to fall back to the variables and the runner's own volumes", file, reason)
	}
	if err != nil {
		return nil, unusable(err.Error())
	}
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, unusable(err.Error())
	}
	if doc == nil {
		return nil, unusable("not a JSON object")
	}
	for _, key := range []string{"credential", "m2", "pnpm"} {
		value, ok := doc[key]
		if !ok {
			continue
		}
		switch v := value.(type) {
		case nil:
			out[key] = ""
		case string:
			name, err := VolumeName(file+"'s "+key, v)
			if err != nil {
				return nil, err
			}
			out[key] = name
		default:
			return nil, invalid("%s's %s is neither a docker volume name nor null: %v", file, key, v)
		}
	}
	return out, nil
}

func writeVolumeRecord(file string, v ExternalVolumes) error {
	null := func(s string) any {
		if s == "" {
			return nil
		}
		return s
	}
	// Vert.x's encodePrettily: two-space indent, " : " separators.
	text := fmt.Sprintf("{\n  \"credential\" : %s,\n  \"m2\" : %s,\n  \"pnpm\" : %s\n}\n",
		jsonOf(null(v.Credential)), jsonOf(null(v.M2)), jsonOf(null(v.Pnpm)))
	if b, err := os.ReadFile(file); err == nil && string(b) == text {
		return nil
	}
	if err := statefile.WriteAtomic(file, []byte(text), 0o644); err != nil {
		return invalid("cannot write %s: %s", file, err.Error())
	}
	return nil
}

func jsonOf(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func parseBuildkit(env Env) (Buildkit, error) {
	b := Buildkit{Image: DefaultBuildkitImage}
	if raw := env.get(BuildkitImage); !blank(raw) {
		img := strings.TrimSpace(raw)
		if !imageRef.MatchString(img) {
			return Buildkit{}, invalid("%s is not an image reference: '%s'", identity.Env(BuildkitImage), img)
		}
		b.Image = img
	}
	positiveInt := func(name string) (int, error) {
		raw := env.get(name)
		if blank(raw) {
			return 0, nil
		}
		n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 32)
		if err != nil || n < 1 {
			return 0, invalid("%s is not a positive integer: '%s'", identity.Env(name), strings.TrimSpace(raw))
		}
		return int(n), nil
	}
	var err error
	if b.MaxParallelism, err = positiveInt(BuildkitMaxParallelism); err != nil {
		return Buildkit{}, err
	}
	if b.ConcurrentBuilds, err = positiveInt(BuilderConcurrentBuilds); err != nil {
		return Buildkit{}, err
	}
	for _, item := range items(env.get(BuildkitHTTPRegistries)) {
		if !registry.MatchString(item) {
			return Buildkit{}, invalid("%s has an entry that is not host[:port]: '%s'", identity.Env(BuildkitHTTPRegistries), item)
		}
		b.HTTPRegistries = append(b.HTTPRegistries, item)
	}
	for _, item := range items(env.get(BuildkitRegistryMirrors)) {
		if !Mirror(item) {
			return Buildkit{}, invalid("%s has an entry that is not from=to: '%s'", identity.Env(BuildkitRegistryMirrors), item)
		}
		b.RegistryMirrors = append(b.RegistryMirrors, item)
	}
	return b, nil
}

// Mirror reports whether pair is a from=to registry mirror.
func Mirror(pair string) bool {
	split := strings.IndexByte(pair, '=')
	return split > 0 && registry.MatchString(pair[:split]) && mirrorTarget.MatchString(pair[split+1:])
}

func items(value string) []string {
	var out []string
	if blank(value) {
		return out
	}
	for _, item := range strings.Split(value, ",") {
		if !blank(item) {
			out = append(out, strings.TrimSpace(item))
		}
	}
	return out
}

func parseReserve(env Env, log *slog.Logger) Reserve {
	raw := env.get(PullReserve)
	if blank(raw) {
		return DefaultReserve
	}
	r, ok := ReadReserve(raw)
	if !ok {
		if log != nil {
			log.Warn(fmt.Sprintf("system-runner cannot read %s=%s (for example 20GiB,15%%): the pull reserve is 20 GiB or 15%%",
				identity.Env(PullReserve), raw))
		}
		return DefaultReserve
	}
	return r
}

// ReadReserve reads "20GiB,15%"-shaped text: any of a size and a share, comma separated.
func ReadReserve(raw string) (Reserve, bool) {
	r := Reserve{}
	for _, part := range strings.Split(raw, ",") {
		p := strings.ToLower(strings.TrimSpace(part))
		if p == "" {
			return Reserve{}, false
		}
		if m := reservePct.FindStringSubmatch(p); m != nil {
			pct, _ := strconv.ParseFloat(m[1], 64)
			if pct > 100 {
				return Reserve{}, false
			}
			r.Percent = pct
			continue
		}
		m := reserveBytes.FindStringSubmatch(p)
		if m == nil {
			return Reserve{}, false
		}
		n, _ := strconv.ParseFloat(m[1], 64)
		r.Bytes = int64(n * float64(reserveUnit(m[2])))
	}
	return r, true
}

func reserveUnit(u string) int64 {
	switch u {
	case "k", "kb", "kib":
		return 1024
	case "m", "mb", "mib":
		return 1024 * 1024
	case "g", "gb", "gib":
		return GiB
	case "t", "tb", "tib":
		return GiB * 1024
	}
	return 1
}

func parseHostCleanup(env Env, log *slog.Logger) HostCleanup {
	c := DefaultHostCleanup
	warn := func(name, raw string, fallback any) {
		if log != nil {
			log.Warn(fmt.Sprintf("system-runner cannot read %s=%s: it is %v", identity.Env(name), raw, fallback))
		}
	}
	if raw := env.get(GCBusyImageSize); !blank(raw) {
		if v, ok := CleanupSize(strings.TrimSpace(raw)); ok {
			c.BusyImageBytes = v
		} else {
			warn(GCBusyImageSize, raw, c.BusyImageBytes)
		}
	}
	for _, d := range []struct {
		name string
		into *time.Duration
	}{{GCRemovalPause, &c.RemovalPause}, {DiskUsageBackoff, &c.DiskUsageBackoff}} {
		if raw := env.get(d.name); !blank(raw) {
			if v, ok := CleanupDuration(strings.TrimSpace(raw)); ok {
				*d.into = v
			} else {
				warn(d.name, raw, javaDuration(*d.into))
			}
		}
	}
	return c
}

// CleanupSize reads "1GB"-shaped text: decimal kb/mb/gb/tb, binary kib/mib/gib/tib, bytes bare.
func CleanupSize(raw string) (int64, bool) {
	m := cleanupSize.FindStringSubmatch(strings.ToLower(strings.TrimSpace(raw)))
	if m == nil {
		return 0, false
	}
	factor := map[string]float64{"": 1, "b": 1, "kb": 1e3, "mb": 1e6, "gb": 1e9, "tb": 1e12,
		"kib": 1024, "mib": 1024 * 1024, "gib": 1024 * 1024 * 1024, "tib": 1024 * 1024 * 1024 * 1024}[m[2]]
	n, _ := strconv.ParseFloat(m[1], 64)
	return int64(math.Round(n * factor)), true
}

// CleanupDuration reads whole seconds, or an ISO-8601 duration (PT10S, PT1H, P1D).
func CleanupDuration(raw string) (time.Duration, bool) {
	v := strings.TrimSpace(raw)
	if allDigitsOnly.MatchString(v) {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return 0, false
		}
		return time.Duration(n) * time.Second, true
	}
	m := isoDuration.FindStringSubmatch(strings.ToUpper(v))
	if m == nil || v == "P" || strings.HasSuffix(strings.ToUpper(v), "T") {
		return 0, false
	}
	var d time.Duration
	num := func(s string) float64 {
		if s == "" {
			return 0
		}
		f, _ := strconv.ParseFloat(s, 64)
		return f
	}
	d += time.Duration(num(m[1]) * float64(24*time.Hour))
	d += time.Duration(num(m[2]) * float64(time.Hour))
	d += time.Duration(num(m[3]) * float64(time.Minute))
	d += time.Duration(num(m[4]) * float64(time.Second))
	return d, true
}

// javaDuration spells d as java.time.Duration.toString does for whole units.
func javaDuration(d time.Duration) string {
	if d == 0 {
		return "PT0S"
	}
	out := "PT"
	h := d / time.Hour
	d -= h * time.Hour
	m := d / time.Minute
	d -= m * time.Minute
	if h > 0 {
		out += strconv.FormatInt(int64(h), 10) + "H"
	}
	if m > 0 {
		out += strconv.FormatInt(int64(m), 10) + "M"
	}
	if d > 0 {
		out += strconv.FormatFloat(d.Seconds(), 'f', -1, 64) + "S"
	}
	return out
}

func parseHandover(env Env) (bool, error) {
	raw := env.get(ClaudeHandover)
	if blank(raw) {
		return true, nil
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true":
		return true, nil
	case "false":
		return false, nil
	}
	return false, invalid("%s must be true or false, not %s", identity.Env(ClaudeHandover), raw)
}
