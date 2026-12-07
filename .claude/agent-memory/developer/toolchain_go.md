---
name: toolchain-go
description: where to find the go binary in this sandbox when "go" is not on PATH
metadata:
  type: reference
---

In this sandbox `go` is not on the default `PATH`. It is installed at `/home/claude/tools/go/bin/go`
(go1.27.4 at last check). Prepend it: `export PATH=$PATH:/home/claude/tools/go/bin` before running
`go build`/`go vet`/`go test`/`gofmt` for `workspace/iwfcam-bridge`. `gofmt` lives in the same dir.
