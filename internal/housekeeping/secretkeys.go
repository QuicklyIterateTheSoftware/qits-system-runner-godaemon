package housekeeping

import (
	"regexp"
	"strings"
)

// Which environment keys name a secret: the rule the runner redacts a log or an
// exec by, and qits-system redacts an inspect by (qits-1621). Java: the
// protocol's SecretKeys, which qits-system-golib does not carry.
//
// The key is read by its segments (split on every non-alphanumeric character,
// case ignored), never by substring: AUTH inside GIT_AUTHOR_NAME is no match. A
// key is secret when any segment is one of secretSegments, two consecutive
// segments are API KEY or PRIVATE KEY, a segment AUTH is followed by HEADER, or
// the last segment is AUTH.
var secretSegments = map[string]bool{
	"TOKEN": true, "SECRET": true, "PASSWORD": true, "PASSWD": true,
	"CREDENTIAL": true, "CREDENTIALS": true, "APIKEY": true, "AUTHORIZATION": true,
}

var keyQualifiers = map[string]bool{"API": true, "PRIVATE": true}

var segmentSplit = regexp.MustCompile(`[^A-Z0-9]+`)

// IsSecretKey reports whether key's value is a secret; a blank key is not.
func IsSecretKey(key string) bool {
	var segments []string
	for _, s := range segmentSplit.Split(strings.ToUpper(key), -1) {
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
