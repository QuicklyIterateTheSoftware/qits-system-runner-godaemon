package runner

import (
	"context"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// SubpathEngine is the first docker Engine whose --mount takes volume-subpath.
const SubpathEngine = 26

// EngineMajor is the major version of docker's "26.1.5+dfsg1"; nil for anything else.
func EngineMajor(version string) *int {
	v := strings.TrimSpace(version)
	end := 0
	for end < len(v) && end < 4 && unicode.IsDigit(rune(v[end])) {
		end++
	}
	if end == 0 || (end < len(v) && v[end] != '.') {
		return nil
	}
	n, _ := strconv.Atoi(v[:end])
	return &n
}

// ReadEngineMajor asks the docker Engine for its major version; nil when it
// did not answer, or said what is no version. Nothing is kept: the caller
// keeps an answer, and asks again after none.
func (d *Docker) ReadEngineMajor(ctx context.Context, deadline time.Duration) *int {
	answered := d.RunWithin(ctx, d.Argv.Version("{{.Server.Version}}"), deadline)
	if !answered.OK() {
		return nil
	}
	return EngineMajor(answered.Stdout)
}
