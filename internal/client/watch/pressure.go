package watch

import (
	"context"
	"errors"
	"net"
	"syscall"
	"time"

	"github.com/jssblck/akari/internal/client/upload"
)

// pressureFailure reports whether err means the machine or the server is
// overloaded, so the worker should requeue the file and back off instead of
// moving on. Anything else is a problem with the one file and is only logged.
func pressureFailure(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, upload.ErrRetryableStatus) {
		return true
	}
	for _, capacity := range capacityErrnos {
		if errors.Is(err, capacity) {
			return true
		}
	}
	var networkError net.Error
	if !errors.As(err, &networkError) {
		return false
	}
	// Every syscall.Errno satisfies net.Error, so a bare errno here is a local
	// syscall failure such as a deleted or unreadable transcript, not a network
	// failure. The net and HTTP packages wrap real network errnos in their own
	// error types, which errors.As finds first.
	_, bareErrno := networkError.(syscall.Errno)
	return !bareErrno
}

// capacityErrnos are the syscall failures that mean the machine is out of a
// shared resource, so retrying any file right away would fail the same way.
var capacityErrnos = []error{syscall.EAGAIN, syscall.EMFILE, syscall.ENFILE, syscall.ENOMEM, syscall.ENOBUFS}

func waitForPressureBackoff(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}
