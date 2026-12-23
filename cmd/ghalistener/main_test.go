package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

func TestValidateSession(t *testing.T) {
	sessionID := uuid.MustParse("11111111-2222-3333-4444-555555555555")

	tests := map[string]struct {
		session scaleset.RunnerScaleSetSession
		wantErr string
	}{
		"valid https queue url": {
			session: scaleset.RunnerScaleSetSession{
				SessionID:       sessionID,
				MessageQueueURL: "https://broker.actions.githubusercontent.com/scalesets/message?sessionId=123",
				Statistics:      &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1},
			},
		},
		"valid http queue url": {
			session: scaleset.RunnerScaleSetSession{
				SessionID:       sessionID,
				MessageQueueURL: "http://localhost:8080/scalesets/message?sessionId=123",
			},
		},
		"empty queue url": {
			session: scaleset.RunnerScaleSetSession{
				SessionID:       sessionID,
				MessageQueueURL: "",
				Statistics:      &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 0},
			},
			wantErr: "empty messageQueueUrl (sessionId=11111111-2222-3333-4444-555555555555)",
		},
		"whitespace queue url": {
			session: scaleset.RunnerScaleSetSession{
				SessionID:       sessionID,
				MessageQueueURL: "   ",
			},
			wantErr: "empty messageQueueUrl",
		},
		"leading whitespace queue url": {
			session: scaleset.RunnerScaleSetSession{
				SessionID:       sessionID,
				MessageQueueURL: " https://broker.actions.githubusercontent.com/scalesets/message",
			},
			wantErr: "malformed messageQueueUrl",
		},
		"trailing whitespace queue url": {
			session: scaleset.RunnerScaleSetSession{
				SessionID:       sessionID,
				MessageQueueURL: "https://broker.actions.githubusercontent.com/scalesets/message\n",
			},
			wantErr: "malformed messageQueueUrl",
		},
		"relative queue url missing scheme and host": {
			session: scaleset.RunnerScaleSetSession{
				SessionID:       sessionID,
				MessageQueueURL: "/scalesets/message",
			},
			wantErr: "malformed messageQueueUrl",
		},
		"queue url missing host": {
			session: scaleset.RunnerScaleSetSession{
				SessionID:       sessionID,
				MessageQueueURL: "https://",
			},
			wantErr: "malformed messageQueueUrl",
		},
		"queue url missing hostname with port": {
			session: scaleset.RunnerScaleSetSession{
				SessionID:       sessionID,
				MessageQueueURL: "https://:443/scalesets/message",
			},
			wantErr: "malformed messageQueueUrl",
		},
		"unsupported scheme queue url": {
			session: scaleset.RunnerScaleSetSession{
				SessionID:       sessionID,
				MessageQueueURL: "ftp://broker.actions.githubusercontent.com/scalesets/message",
			},
			wantErr: "malformed messageQueueUrl",
		},
		"javascript scheme queue url": {
			session: scaleset.RunnerScaleSetSession{
				SessionID:       sessionID,
				MessageQueueURL: "javascript://broker.actions.githubusercontent.com/%0aalert(1)",
			},
			wantErr: "malformed messageQueueUrl",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			err := validateSession(tc.session)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.ErrorIs(t, err, errInvalidSession)
			assert.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestInvalidSessionWait(t *testing.T) {
	tests := map[string]struct {
		err     error
		attempt int
		ok      bool
		minWait time.Duration
	}{
		"not an invalid session error": {
			err: errors.New("boom"),
			ok:  false,
		},
		"first attempt uses initial wait": {
			err:     fmt.Errorf("wrapped: %w", errInvalidSession),
			attempt: 0,
			ok:      true,
			minWait: invalidSessionInitialWait,
		},
		"second attempt doubles wait": {
			err:     errInvalidSession,
			attempt: 1,
			ok:      true,
			minWait: 2 * invalidSessionInitialWait,
		},
		"fourth attempt backs off further": {
			err:     errInvalidSession,
			attempt: 3,
			ok:      true,
			minWait: 8 * invalidSessionInitialWait,
		},
		"large attempt count caps at max without overflow": {
			err:     errInvalidSession,
			attempt: 100,
			ok:      true,
			minWait: invalidSessionMaxWait,
		},
		"found inside a joined error": {
			err:     errors.Join(errors.New("other"), errInvalidSession),
			attempt: 0,
			ok:      true,
			minWait: invalidSessionInitialWait,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			wait, ok := invalidSessionWait(tc.err, tc.attempt)
			assert.Equal(t, tc.ok, ok)
			if !tc.ok {
				assert.Zero(t, wait)
				return
			}
			assert.GreaterOrEqual(t, wait, tc.minWait)
			assert.Less(t, wait, tc.minWait+invalidSessionMaxJitter)
		})
	}
}

func TestRunLoop(t *testing.T) {
	t.Run("retries invalid sessions with exponential backoff until healthy", func(t *testing.T) {
		var sleeps []time.Duration
		calls := 0
		err := runLoop(
			context.Background(),
			func(context.Context) error {
				calls++
				if calls <= 3 {
					return validateSession(scaleset.RunnerScaleSetSession{})
				}
				return nil
			},
			func(_ context.Context, d time.Duration) bool {
				sleeps = append(sleeps, d)
				return true
			},
		)

		require.NoError(t, err)
		assert.Equal(t, 4, calls)
		require.Len(t, sleeps, 3)
		assert.GreaterOrEqual(t, sleeps[0], 5*time.Second)
		assert.Less(t, sleeps[0], 10*time.Second)
		assert.GreaterOrEqual(t, sleeps[1], 10*time.Second)
		assert.Less(t, sleeps[1], 15*time.Second)
		assert.GreaterOrEqual(t, sleeps[2], 20*time.Second)
		assert.Less(t, sleeps[2], 25*time.Second)
	})

	t.Run("resets invalid session backoff after a rate limit error", func(t *testing.T) {
		var sleeps []time.Duration
		calls := 0
		err := runLoop(
			context.Background(),
			func(context.Context) error {
				calls++
				switch calls {
				case 1, 2:
					return errInvalidSession
				case 3:
					return &scaleset.RateLimitError{
						Kind:       scaleset.RateLimitPrimary,
						RetryAfter: 2 * time.Minute,
					}
				case 4:
					return errInvalidSession
				default:
					return nil
				}
			},
			func(_ context.Context, d time.Duration) bool {
				sleeps = append(sleeps, d)
				return true
			},
		)

		require.NoError(t, err)
		require.Len(t, sleeps, 4)
		// Fourth sleep should restart from invalidSessionInitialWait (5s), not 20s.
		assert.GreaterOrEqual(t, sleeps[3], invalidSessionInitialWait)
		assert.Less(t, sleeps[3], invalidSessionInitialWait+invalidSessionMaxJitter)
	})

	t.Run("exits cleanly when context is canceled during backoff", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		calls := 0
		err := runLoop(
			ctx,
			func(context.Context) error {
				calls++
				return errInvalidSession
			},
			func(_ context.Context, _ time.Duration) bool {
				cancel()
				return false
			},
		)

		require.NoError(t, err)
		assert.Equal(t, 1, calls)
	})

	t.Run("returns non-retryable errors immediately without sleeping", func(t *testing.T) {
		boom := errors.New("unexpected failure")
		slept := false
		err := runLoop(
			context.Background(),
			func(context.Context) error {
				return boom
			},
			func(_ context.Context, _ time.Duration) bool {
				slept = true
				return true
			},
		)

		assert.ErrorIs(t, err, boom)
		assert.False(t, slept)
	})
}
