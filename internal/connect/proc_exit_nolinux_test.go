//go:build !linux && !windows

package connect

import "testing"

func withoutSubreaper(*testing.T) {}
