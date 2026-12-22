// Package runner is the small shared vocabulary every area imports: lease ids,
// the session handle that sends frames back to qits-system, the docker handle,
// the environment an area is constructed with, and the few value types that
// cross area boundaries (teardown items, successor networking, health check
// results, housekeeping passes, the "not ported" error).
//
// It imports nothing of this module but identity, settings and logging, so any
// area can import it and nothing here ever needs to change for an area to be
// ported. The session and the dispatcher implement what this package declares;
// areas only consume it.
package runner
