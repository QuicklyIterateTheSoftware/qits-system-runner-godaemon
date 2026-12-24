// Package nodescontrol is a committed copy of nodes-control-goservice's golden
// masters, from project nodes; README.md says of which version.
//
// It is a copy because no repository of the project qits may name a module of
// another project in go.mod (qits-5163). nodes-control-goservice verifies this
// runner's published pact in its own release, so the copy only has to describe
// what this runner calls.
package nodescontrol

import "embed"

// FS holds the golden-masters directory.
//
//go:embed all:golden-masters
var FS embed.FS
