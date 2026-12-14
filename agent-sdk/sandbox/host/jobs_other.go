//go:build !darwin && !linux && !windows

package host

import "errors"

func drainCancelledJobs(int) error {
	return errors.New("cannot verify job-control process exit on this platform")
}
