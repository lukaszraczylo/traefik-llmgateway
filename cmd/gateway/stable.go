package main

import (
	"bytes"
	"context"
	"errors"
	"time"
)

const (
	stablePause = 200 * time.Millisecond
	// stableAttempts bounds how long a file under constant rewrite can hold startup or SIGHUP.
	stableAttempts = 25
)

var errUnstableConfig = errors.New("the config file keeps changing")

// readStable returns the content once two reads, pause apart, agree.
// It cannot detect a writer that stalls for longer than pause; only an atomic rename can.
func readStable(ctx context.Context, read func() ([]byte, error), pause time.Duration) ([]byte, error) {
	prev, err := read()
	if err != nil {
		return nil, err
	}
	for range stableAttempts {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(pause):
		}
		next, err := read()
		if err != nil {
			return nil, err
		}
		if bytes.Equal(prev, next) {
			return next, nil
		}
		prev = next
	}
	return nil, errUnstableConfig
}
