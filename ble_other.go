//go:build !linux

package main

import "tinygo.org/x/bluetooth"

// abortPlatformConnect is a no-op where Connect honors ConnectionTimeout.
// Darwin cancels the attempt when that timeout fires. Linux does not,
// and aborts through BlueZ instead.
func abortPlatformConnect(bluetooth.Address) {}
