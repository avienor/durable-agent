package durable

import (
	"context"
	"errors"
	"time"

	"github.com/avienor/durable-agent/model"
)

var backoff = []time.Duration{1 * time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}

var maxAttempts = len(backoff) + 1

func (h *Harness) retryAt(n int, msg model.Message, err error) (time.Time, bool) {
	if n >= maxAttempts || msg.StopReason != model.StopError || !retryable(err) {
		return time.Time{}, false
	}
	return h.now().Add(backoff[n-1]), true
}

func retryable(err error) bool {
	return errors.Is(err, errInterrupted) || errors.Is(err, model.ErrBrokenStream) || errors.Is(err, model.ErrBusy)
}

func sleep(ctx context.Context, d time.Duration, wake <-chan struct{}) (woke bool, err error) {
	if d <= 0 {
		return false, ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return false, nil
	case <-wake:
		return true, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}
