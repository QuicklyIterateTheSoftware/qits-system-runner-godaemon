package volumes

import (
	"errors"
	"strings"
	"unicode"

	"qits.wohlben.eu/qits-integrations-golib/docker"
)

// The release work's own command lines (qits-5028), belted as
// integrations-golib's Argv belts its own: the two verbs it has no builder
// for, a bound volume create and a top.

// BoundVolumeCreate is `volume create --driver local --opt type=none --opt
// o=bind --opt device=<device> (--label K=V)* <name>`: a local volume bound to
// a directory, made without a container (qits-5028; it was a helper's
// --mount). Labels in the caller's order; the device an absolute path.
func BoundVolumeCreate(a docker.Argv, name, device string, labels []docker.KeyValue) ([]string, error) {
	if _, err := docker.RequireVolumeName(name); err != nil {
		return nil, err
	}
	if !strings.HasPrefix(device, "/") || strings.Contains(device+"/", "/../") || strings.ContainsRune(device, ',') ||
		strings.IndexFunc(device, unicode.IsControl) >= 0 {
		return nil, errors.New("Invalid bind device: " + docker.Safely(device))
	}
	argv := []string{a.Binary, "volume", "create", "--driver", "local",
		"--opt", "type=none", "--opt", "o=bind", "--opt", "device=" + device}
	for _, l := range labels {
		if _, err := docker.RequireExtraLabelKey(l.Key); err != nil {
			return nil, err
		}
		if strings.IndexFunc(l.Value, unicode.IsControl) >= 0 {
			return nil, errors.New("Invalid label value: " + docker.Safely(l.Value))
		}
		argv = append(argv, "--label", l.Key+"="+l.Value)
	}
	return append(argv, name), nil
}

// Top is `top <reference> -o pid,args`: every process of a container with
// its whole command line, as the host's ps prints it (qits-5028).
func Top(a docker.Argv, reference string) ([]string, error) {
	if _, err := docker.RequireReference(reference); err != nil {
		return nil, err
	}
	return []string{a.Binary, "top", reference, "-o", "pid,args"}, nil
}
