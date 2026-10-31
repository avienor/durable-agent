package durable

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/avienor/iona/internal/model"
)

// backoff is how long the harness waits after failed attempt n before
// attempt n+1: backoff[n-1]. A turn gets one attempt more than it has waits.
var backoff = []time.Duration{1 * time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}

var maxAttempts = len(backoff) + 1

// retryAt returns when attempt n+1 may start, after attempt n ended with msg
// and err, or false when the turn ends with attempt n.
func (h *Harness) retryAt(n int, msg model.Message, err error) (time.Time, bool) {
	if n >= maxAttempts || msg.StopReason != model.StopError || !retryable(err) {
		return time.Time{}, false
	}
	return h.now().Add(backoff[n-1]), true
}

// retryable reports whether asking again may succeed: a crash cut the
// attempt off, the stream broke, the server failed, or it asked us to slow
// down. Plan usage running out does not pass with a few seconds' wait, and
// an error the server reported in a stream, such as response.failed, says
// nothing about passing at all.
func retryable(err error) bool {
	if errors.Is(err, errInterrupted) || errors.Is(err, model.ErrBrokenStream) {
		return true
	}
	var e *model.Error
	if !errors.As(err, &e) {
		return false
	}
	switch {
	case e.HTTPStatus >= 500:
		return true
	case e.HTTPStatus == http.StatusTooManyRequests:
		return !errors.Is(err, model.ErrUsageLimit)
	default:
		return false
	}
}

// sleep returns after d, early with woke when wake fires, or with ctx's
// error if ctx is done first.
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
