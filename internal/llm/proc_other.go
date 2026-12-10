//go:build !unix

package llm

import "os/exec"

// killGroup leaves exec's default: cancellation kills the process.
func killGroup(*exec.Cmd) {}
