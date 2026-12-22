package selfupdate

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// SelfSpec is what the runner's own container was started with, as far as a
// successor inherits it: read from docker inspect of itself, never from the
// install script's template. Java: the toolkit's SelfSpec.
//
// The whole document, parsed defensively, never a --format template: an
// absent key (HostConfig.Mounts on a container started with -v binds only) is
// empty. The image's own Env and Labels entries are subtracted, so the old
// image's PATH is not pinned onto the new one. HostConfig.Dns is deliberately
// not read (qits-2090): resolvers are decided afresh at each rollover.
type SelfSpec struct {
	ID     string
	Image  string
	Env    map[string]string
	Labels map[string]string
	// Binds is HostConfig.Binds, each -v as written.
	Binds []string
	// Mounts is HostConfig.Mounts rendered as --mount values.
	Mounts []string
	// Restart is the restart policy as --restart spells it.
	Restart string
	// Network is HostConfig.NetworkMode.
	Network string
	// KernelLog: HostConfig.Devices maps the host's /dev/kmsg (qits-3206).
	KernelLog bool
	// KVM: HostConfig.Devices maps the host's /dev/kvm (qits-2397).
	KVM bool
}

// ParseSelfSpec parses InspectSelf's answer, subtracting ImageConfig's. Either
// answer that is not the JSON array docker inspect gives for one id is refused.
func ParseSelfSpec(containerJSON, imageJSON string) (SelfSpec, error) {
	container, err := firstObject(containerJSON, "docker inspect")
	if err != nil {
		return SelfSpec{}, err
	}
	image, err := firstObject(imageJSON, "docker image inspect")
	if err != nil {
		return SelfSpec{}, err
	}
	containerConfig := object(container, "Config")
	hostConfig := object(container, "HostConfig")
	imageConfig := object(image, "Config")

	imageEnv := map[string]bool{}
	for _, e := range stringsOf(array(imageConfig, "Env")) {
		imageEnv[e] = true
	}
	env := map[string]string{}
	for _, entry := range stringsOf(array(containerConfig, "Env")) {
		split := strings.IndexByte(entry, '=')
		if split <= 0 || imageEnv[entry] {
			continue
		}
		env[entry[:split]] = entry[split+1:]
	}
	imageLabels := labelsOf(object(imageConfig, "Labels"))
	labels := map[string]string{}
	for key, value := range labelsOf(object(containerConfig, "Labels")) {
		if theirs, ok := imageLabels[key]; !ok || theirs != value {
			labels[key] = value
		}
	}
	mounts := []string{}
	for _, item := range array(hostConfig, "Mounts") {
		if m, ok := item.(map[string]any); ok {
			mounts = append(mounts, mountOf(m))
		}
	}
	devices := hostConfig["Devices"]
	return SelfSpec{
		ID:        stringOr(container, "Id", ""),
		Image:     stringOr(container, "Image", ""),
		Env:       env,
		Labels:    labels,
		Binds:     stringsOf(array(hostConfig, "Binds")),
		Mounts:    mounts,
		Restart:   restartOf(object(hostConfig, "RestartPolicy")),
		Network:   stringOr(hostConfig, "NetworkMode", ""),
		KernelLog: hasDevice(devices, KernelLog),
		KVM:       hasDevice(devices, KVM),
	}, nil
}

// ImageIDOf is the image id ImageConfig should be asked about, read out of InspectSelf's answer.
func ImageIDOf(containerJSON string) (string, error) {
	container, err := firstObject(containerJSON, "docker inspect")
	if err != nil {
		return "", err
	}
	return stringOr(container, "Image", ""), nil
}

// StateVolume is the named volume mounted at stateDir in the container docker
// inspect answered for, read rather than composed: the top-level Mounts first,
// then HostConfig.Binds, then HostConfig.Mounts. A bind of a host path is no
// volume and answers "": a host directory is the operator's. Java:
// Decommission.stateVolume.
func StateVolume(containerJSON, stateDir string) (string, error) {
	text := strings.TrimSpace(containerJSON)
	if text == "" {
		text = "[]"
	}
	var doc []any
	if err := json.Unmarshal([]byte(text), &doc); err != nil {
		return "", fmt.Errorf("docker inspect did not answer JSON: %s", err.Error())
	}
	if len(doc) == 0 {
		return "", nil
	}
	container, ok := doc[0].(map[string]any)
	if !ok {
		return "", nil
	}
	if mounts, ok := container["Mounts"].([]any); ok {
		for _, item := range mounts {
			if m, ok := item.(map[string]any); ok && stringOr(m, "Destination", "") == stateDir {
				if stringOr(m, "Type", "") == "volume" {
					return strings.TrimSpace(stringOr(m, "Name", "")), nil
				}
				return "", nil
			}
		}
	}
	hostConfig := object(container, "HostConfig")
	if hostConfig == nil {
		return "", nil
	}
	for _, bind := range stringsOf(array(hostConfig, "Binds")) {
		parts := strings.Split(bind, ":")
		if len(parts) >= 2 && parts[1] == stateDir {
			if strings.HasPrefix(parts[0], "/") {
				return "", nil
			}
			return parts[0], nil
		}
	}
	for _, item := range array(hostConfig, "Mounts") {
		if m, ok := item.(map[string]any); ok && stringOr(m, "Target", "") == stateDir {
			if stringOr(m, "Type", "") == "volume" {
				return strings.TrimSpace(stringOr(m, "Source", "")), nil
			}
			return "", nil
		}
	}
	return "", nil
}

func firstObject(text, what string) (map[string]any, error) {
	var doc []any
	if err := json.Unmarshal([]byte(strings.TrimSpace(text)), &doc); err != nil {
		return nil, fmt.Errorf("%s did not answer JSON: %s", what, err.Error())
	}
	if len(doc) == 0 {
		return nil, fmt.Errorf("%s answered no object: %s", what, text)
	}
	o, ok := doc[0].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s answered no object: %s", what, text)
	}
	return o, nil
}

func object(o map[string]any, key string) map[string]any {
	if o == nil {
		return nil
	}
	v, _ := o[key].(map[string]any)
	return v
}

func array(o map[string]any, key string) []any {
	if o == nil {
		return nil
	}
	v, _ := o[key].([]any)
	return v
}

func stringOr(o map[string]any, key, fallback string) string {
	if o == nil {
		return fallback
	}
	if v, ok := o[key].(string); ok {
		return v
	}
	return fallback
}

func stringsOf(items []any) []string {
	out := []string{}
	for _, item := range items {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func labelsOf(o map[string]any) map[string]string {
	out := map[string]string{}
	for key, value := range o {
		switch v := value.(type) {
		case nil:
			out[key] = ""
		case string:
			out[key] = v
		default:
			b, _ := json.Marshal(v)
			out[key] = string(b)
		}
	}
	return out
}

// restartOf is --restart's spelling of a RestartPolicy: docker's empty name is "no".
func restartOf(policy map[string]any) string {
	if policy == nil {
		return "no"
	}
	name := stringOr(policy, "Name", "")
	if name == "" {
		return "no"
	}
	if retries, ok := policy["MaximumRetryCount"].(float64); ok && name == "on-failure" && retries > 0 {
		return name + ":" + strconv.FormatInt(int64(retries), 10)
	}
	return name
}

func mountOf(m map[string]any) string {
	out := "type=" + stringOr(m, "Type", "volume") + ",source=" + stringOr(m, "Source", "") +
		",target=" + stringOr(m, "Target", "")
	if ro, ok := m["ReadOnly"].(bool); ok && ro {
		out += ",readonly"
	}
	return out
}

func hasDevice(devices any, hostPath string) bool {
	list, ok := devices.([]any)
	if !ok {
		return false
	}
	for _, item := range list {
		if d, ok := item.(map[string]any); ok {
			if p, ok := d["PathOnHost"].(string); ok && p == hostPath {
				return true
			}
		}
	}
	return false
}
