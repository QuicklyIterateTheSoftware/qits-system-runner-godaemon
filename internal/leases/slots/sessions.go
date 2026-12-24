package slots

import "qits.wohlben.eu/qits-integrations-golib/docker"

// A project's session files (qits-4739). Every agent of the node shares the
// credential volume at /claude-home. A WORKSPACE lease that names its
// project gets that project's session volume mounted over the paths below, so
// it does not see what the agents of other projects wrote.

// SessionFile is one path below /claude-home that a session writes, and the
// path of the same name in a project's session volume.
type SessionFile struct {
	// Path is relative to /claude-home.
	Path string
	// File is true for a file; else it is a directory.
	File bool
}

// SessionFiles is the whole list, and the only place it is spelled.
//
// The rule: a path is in it when a session writes there what was said or done
// in it, as transcripts, prompts, pasted text, copies of edited files, plans,
// tasks, shell state, telemetry and logs.
//
// Left out on purpose, because every project shares it: the sign-in
// (.credentials.json, .kimi-code's own, .gemini/antigravity-cli/antigravity-oauth-token),
// .claude.json, the settings (settings.json, config.toml), plugins, skills and caches. One directory below
// .cache is in the list all the same: claude-cli-nodejs is no cache but the MCP
// logs, whose lines name the session and its directory. A tool replaces
// some of these files by a rename, which a mount over a file would break.
// history.jsonl is only ever appended to, so it can be a mount of its own.
var SessionFiles = []SessionFile{
	{Path: ".claude/projects"},
	{Path: ".claude/file-history"},
	{Path: ".claude/paste-cache"},
	{Path: ".claude/sessions"},
	{Path: ".claude/session-env"},
	{Path: ".claude/shell-snapshots"},
	{Path: ".claude/plans"},
	{Path: ".claude/debug"},
	{Path: ".claude/todos"},
	{Path: ".claude/tasks"},
	{Path: ".claude/telemetry"},
	{Path: ".kimi-code/sessions"},
	{Path: ".kimi-code/logs"},
	{Path: ".gemini/antigravity-cli/brain"},
	{Path: ".cache/claude-cli-nodejs"},
	{Path: ".claude/history.jsonl", File: true},
}

// SessionViews is the writable mounts of sessionVolume over SessionFiles. They
// lie below /claude-home, which the argv names before them; docker mounts the
// shorter path first whatever the order.
func SessionViews(sessionVolume string) []docker.VolumeView {
	out := make([]docker.VolumeView, len(SessionFiles))
	for i, f := range SessionFiles {
		out[i] = docker.VolumeView{VolumeName: sessionVolume, Subpath: f.Path, ContainerPath: ClaudeHome + "/" + f.Path}
	}
	return out
}
