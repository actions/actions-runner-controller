package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/actions/scaleset"
	"github.com/stretchr/testify/assert"
)

func TestRateLimitWait(t *testing.T) {
	tests := map[string]struct {
		err     error
		ok      bool
		minWait time.Duration
	}{
		"not a rate limit": {
			err: errors.New("boom"),
			ok:  false,
		},
		"primary limit waits for the reset": {
			err: fmt.Errorf("failed to create actions message session client: %w",
				fmt.Errorf("failed to get runner registration token on refresh: %w",
					&scaleset.RateLimitError{
						Kind:       scaleset.RateLimitPrimary,
						StatusCode: http.StatusForbidden,
						RetryAfter: 40 * time.Minute,
					},
				),
			),
			ok:      true,
			minWait: 40 * time.Minute,
		},
		"no usable delay falls back": {
			err: fmt.Errorf("failed to get message: %w", &scaleset.RateLimitError{
				Kind:       scaleset.RateLimitSecondary,
				StatusCode: http.StatusTooManyRequests,
			}),
			ok:      true,
			minWait: rateLimitFallbackWait,
		},
		"delay is capped": {
			err: &scaleset.RateLimitError{
				Kind:       scaleset.RateLimitSecondary,
				StatusCode: http.StatusTooManyRequests,
				RetryAfter: 24 * time.Hour,
			},
			ok:      true,
			minWait: rateLimitMaxWait,
		},
		"found inside a joined error": {
			err: errors.Join(errors.New("other"), &scaleset.RateLimitError{
				Kind:       scaleset.RateLimitPrimary,
				StatusCode: http.StatusForbidden,
				RetryAfter: time.Minute,
			}),
			ok:      true,
			minWait: time.Minute,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			wait, ok := rateLimitWait(tc.err)
			assert.Equal(t, tc.ok, ok)
			if !tc.ok {
				assert.Zero(t, wait)
				return
			}
			assert.GreaterOrEqual(t, wait, tc.minWait)
			assert.Less(t, wait, tc.minWait+rateLimitMaxJitter)
		})
	}
}

func TestCreateMessageSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		session := new(scaleset.MessageSessionClient)
		start := time.Now()
		var attempts int
		got, err := createMessageSession(t.Context(), slog.Default(), func(context.Context) (*scaleset.MessageSessionClient, error) {
			attempts++
			if attempts == 1 {
				return nil, fmt.Errorf("session creation failed: %w", scaleset.ConflictError)
			}
			return session, nil
		})
		assert.NoError(t, err)
		assert.Same(t, session, got)
		assert.Equal(t, 2, attempts)
		assert.GreaterOrEqual(t, time.Since(start), 30*time.Second)
		assert.Less(t, time.Since(start), 35*time.Second)

		other := errors.New("session creation failed")
		attempts = 0
		_, err = createMessageSession(t.Context(), slog.Default(), func(context.Context) (*scaleset.MessageSessionClient, error) {
			attempts++
			if attempts > 1 {
				t.Fatal("retried a non-conflict error")
			}
			return nil, other
		})
		assert.ErrorIs(t, err, other)
		assert.Equal(t, 1, attempts)
	})
}

func TestCreateMessageSessionStopsWaitingOnCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		time.AfterFunc(time.Second, cancel)

		start := time.Now()
		var attempts int
		_, err := createMessageSession(ctx, slog.Default(), func(context.Context) (*scaleset.MessageSessionClient, error) {
			attempts++
			return nil, scaleset.ConflictError
		})
		assert.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, 1, attempts)
		assert.Equal(t, time.Second, time.Since(start))
	})
}

func TestCreateMessageSessionTimesOut(t *testing.T) {
	for _, inFlight := range []bool{false, true} {
		name := "persistent conflict"
		if inFlight {
			name = "in-flight request"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				_, err := createMessageSession(t.Context(), slog.Default(), func(ctx context.Context) (*scaleset.MessageSessionClient, error) {
					if time.Since(start) >= 5*time.Minute {
						t.Fatal("started a request after the retry deadline")
					}
					if inFlight {
						select {
						case <-ctx.Done():
							return nil, ctx.Err()
						case <-time.After(6 * time.Minute):
							t.Fatal("in-flight request outlasted the retry deadline")
						}
					}
					return nil, scaleset.ConflictError
				})
				assert.ErrorIs(t, err, context.DeadlineExceeded)
				assert.Equal(t, 5*time.Minute, time.Since(start))
			})
		})
	}
}
