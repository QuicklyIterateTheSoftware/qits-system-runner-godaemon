package session

import (
	"os"
	"runtime"
	"strings"
)

// DockerSocket is where the install script mounts the node's docker socket.
const DockerSocket = "/var/run/docker.sock"

// HostFacts is what the runner knows of its host without asking anyone.
// Java: HostFacts.
type HostFacts struct {
	Docker bool
	Arch   string
	OS     string
}

// ReadHostFacts reads this process's host: docker is the socket's presence,
// arch and os spelled as an image platform (amd64, arm64; linux).
func ReadHostFacts() HostFacts {
	_, err := os.Stat(DockerSocket)
	return HostFacts{Docker: err == nil, Arch: runtime.GOARCH, OS: strings.ToLower(runtime.GOOS)}
}
