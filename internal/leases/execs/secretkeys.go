package execs

import (
	"regexp"
	"strings"
)

// Java: system-runner-protocol's SecretKeys, which qits-system-golib's protocol
// does not carry. Ported here; it belongs in the golib beside the frames.

var (
	secretSegments = map[string]bool{"TOKEN": true, "SECRET": true, "PASSWORD": true, "PASSWD": true,
		"CREDENTIAL": true, "CREDENTIALS": true, "APIKEY": true, "AUTHORIZATION": true}
	keyQualifiers = map[string]bool{"API": true, "PRIVATE": true}
	nonAlnum      = regexp.MustCompile(`[^A-Z0-9]+`)
)

// IsSecret reports whether key's value is a secret, read by its segments
// (split on every non-alphanumeric character, case ignored), never by
// substring: a segment TOKEN, SECRET, PASSWORD, PASSWD, CREDENTIAL(S), APIKEY
// or AUTHORIZATION; API KEY or PRIVATE KEY; AUTH HEADER; or a last segment AUTH.
func IsSecret(key string) bool {
	var segments []string
	for _, s := range nonAlnum.Split(strings.ToUpper(key), -1) {
		if s != "" {
			segments = append(segments, s)
		}
	}
	if len(segments) == 0 {
		return false
	}
	for i, s := range segments {
		if secretSegments[s] {
			return true
		}
		if i > 0 && s == "KEY" && keyQualifiers[segments[i-1]] {
			return true
		}
		if s == "AUTH" && i+1 < len(segments) && segments[i+1] == "HEADER" {
			return true
		}
	}
	return segments[len(segments)-1] == "AUTH"
}
