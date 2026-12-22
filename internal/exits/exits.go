// Package exits holds the runner's process exit codes, the same numbers and
// meanings as the Java toolkit's RunnerExit. The install script and the
// operator's docker restart policy read them, so they never change.
package exits

const (
	// OK is an orderly exit: retired, decommissioned, or its credentials revoked.
	// Docker's restart policy has been taken away first where that applies.
	OK = 0
	// Misconfigured is a setting that cannot be read: nothing was started.
	Misconfigured = 2
	// Unreachable is a registration that could not reach qits-system (transport
	// error, or a non-200 answer that is not a 4xx refusal).
	Unreachable = 3
	// CapabilityMismatch is an Ack whose capabilityVersion this binary does not speak.
	CapabilityMismatch = 4
	// RegistrationRefused is a 4xx answer to the registration: the token is spent,
	// wrong or revoked.
	RegistrationRefused = 5
	// BadCredentials is a client.json that cannot be read or used, or a
	// registration answer that is not a usable client.
	BadCredentials = 6
)

// Error is an error that carries the exit code the process ends with.
type Error struct {
	Code    int
	Message string
}

func (e *Error) Error() string { return e.Message }

// New is an Error with code and message.
func New(code int, message string) *Error { return &Error{Code: code, Message: message} }
