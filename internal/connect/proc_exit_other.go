//go:build !linux && !darwin

package connect

// waitExited: no way here to see the exit without reaping the child, so
// the caller learns of it from cmd.Wait. Windows needs none: the job, not
// a process number, names the tree.
func waitExited(int) bool { return false }
