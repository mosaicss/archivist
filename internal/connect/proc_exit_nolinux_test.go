//go:build !linux

package connect

import "testing"

func withoutSubreaper(*testing.T) {}
