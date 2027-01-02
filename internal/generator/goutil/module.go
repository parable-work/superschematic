package goutil

import "github.com/parable-work/superschematic/internal/toolsenv"

// GoVersion is the go directive of every module the generators write and the
// Go image a generated Dockerfile builds in: tools.env's GO_VERSION, which
// every go.mod in the repository states too.
const GoVersion = toolsenv.GoVersion

// ZeroVersion is the version a go.mod requires a module at when a replace
// points it at a directory, as the generated modules require one another.
const ZeroVersion = "v0.0.0-00010101000000-000000000000"
