package main

import (
	"context"
	"strings"
	"time"
	"unicode/utf8"
)

// Processor does the real work for one task.
//
// It gets a context. If the context is canceled or its time runs out,
// the processor must stop and return the context error.
type Processor interface {
	Process(ctx context.Context, text string) (Result, error)
}

// TextProcessor counts words and runes (letters) in a text.
type TextProcessor struct {
	// Delay pretends the work is slow. 0 means "no waiting".
	// It is only used so you can watch tasks go Queued -> Processing -> Completed
	// and so timeouts can really happen.
	Delay time.Duration
}

func (p TextProcessor) Process(ctx context.Context, text string) (Result, error) {
	// If nobody wants the answer anymore, do not start.
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}

	if p.Delay > 0 {
		timer := time.NewTimer(p.Delay)
		defer timer.Stop()

		// Wait for the "slow work" OR for the context to stop us,
		// whichever comes first.
		select {
		case <-timer.C:
		case <-ctx.Done():
			return Result{}, ctx.Err()
		}
	}

	return Result{
		Words: len(strings.Fields(text)),
		Runes: utf8.RuneCountInString(text),
	}, nil
}
