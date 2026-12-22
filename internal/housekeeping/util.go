package housekeeping

import (
	"encoding/json"
	"strings"
	"unicode/utf8"

	"qits.wohlben.eu/qits-integrations-golib/docker"

	"qits.wohlben.eu/qits-system-runner-godaemon/internal/identity"
)

// errorChars is how much of docker's words a report row carries.
const errorChars = 500

// brief is text stripped and cut to errorChars characters.
func brief(text string) string {
	v := strings.TrimSpace(text)
	if utf8.RuneCountInString(v) <= errorChars {
		return v
	}
	return string([]rune(v)[:errorChars])
}

// lines is the non-blank lines of output, stripped (Java: String.lines, strip, non-empty).
func lines(output string) []string { return docker.LinesOf(output) }

// ownsName is RunnerIdentity.ownsName: the runner's own name prefix.
func ownsName(name string) bool { return strings.HasPrefix(name, identity.NamePrefix+"-") }

// safeName is a docker reference, nothing docker could read as an option.
func safeName(name string) bool {
	_, err := docker.RequireReference(name)
	return err == nil
}

// orNull spells a missing name as Java's string concatenation does.
func orNull(s *string) string {
	if s == nil {
		return "null"
	}
	return *s
}

// encode is v as JSON; a value that cannot be encoded is "null" (never the case
// for the report types here).
func encode(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "null"
	}
	return string(b)
}

// ptr is &v.
func ptr[T any](v T) *T { return &v }
