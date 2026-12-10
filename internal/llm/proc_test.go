package llm_test

import (
	"os"
	"strconv"
	"syscall"
)

func atoi(s string) int {
	n, _ := strconv.Atoi(s) // a bad pid fails FindProcess or Signal
	return n
}

func sigZero() os.Signal { return syscall.Signal(0) }
