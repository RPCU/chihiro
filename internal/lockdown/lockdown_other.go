//go:build !linux

// Package lockdown only does something on Linux.
package lockdown

import "errors"

// Apply always fails here.
func Apply() error { return errors.New("only available on Linux") }
