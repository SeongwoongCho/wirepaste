//go:build !windows

package main

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"time"
)

// A clipboard tool can wait forever for the program that owns the clipboard.
const (
	quick = 2 * time.Second // Claude Code waits 3 s to hear whether there is an image
	slow  = 15 * time.Second
)

var errTooSlow = errors.New("the program that owns the clipboard does not answer")

func output(limit time.Duration, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return nil, fmt.Errorf("%s: %w", name, errTooSlow)
	}
	return out, err
}
