//go:build !darwin

package main

import (
	"os"
	"syscall"
)

func watcherSignal(_ string, pid int) (func() error, error) {
	process, err := os.FindProcess(pid)
	if err != nil {
		return nil, err
	}
	return func() error { defer process.Release(); return process.Signal(syscall.SIGTERM) }, nil
}
