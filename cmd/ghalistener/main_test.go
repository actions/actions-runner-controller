package main

import (
	"errors"
	"fmt"
	"net/http"
	"testing"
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
