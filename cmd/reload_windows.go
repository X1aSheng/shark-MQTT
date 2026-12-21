//go:build windows

package main

import "os"

func reloadAuthSignals() <-chan os.Signal {
	return make(chan os.Signal)
}
