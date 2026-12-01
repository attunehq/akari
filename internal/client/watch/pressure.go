package watch

import (
	"context"
	"errors"
	"io/fs"
	"net"
	"syscall"
	"time"

	"github.com/jssblck/akari/internal/client/upload"
)

func pressureFailure(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, syscall.EAGAIN) || errors.Is(err, upload.ErrRetryableStatus) {
		return true
	}
	var networkError net.Error
	if !errors.As(err, &networkError) {
		return false
	}
	// A missing transcript's PathError unwraps to an errno that implements
	// net.Error. A transport error can wrap the same errno in a net.OpError.
	errno, isErrno := networkError.(syscall.Errno)
	return !isErrno || !errors.Is(errno, fs.ErrNotExist)
}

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
