//go:build !linux && !darwin && !dragonfly && !freebsd && !netbsd && !openbsd

package command

import "errors"

// AwaitExit has no way here to wait for a process without reaping it.
func AwaitExit(int) error { return errors.ErrUnsupported }
