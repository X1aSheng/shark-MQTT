//go:build unix

package main

import (
	"os"
	"os/signal"
	"syscall"
)

func reloadAuthSignals() <-chan os.Signal {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGHUP)
	return ch
}
