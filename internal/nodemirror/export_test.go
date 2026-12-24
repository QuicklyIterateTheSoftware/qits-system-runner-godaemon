package nodemirror

// PullEnded waits for the pull of a replacement's image to end; between passes only.
func (a *Area) PullEnded() {
	if a.pulling != nil {
		<-a.pulling.done
	}
}
