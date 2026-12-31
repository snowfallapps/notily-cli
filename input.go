package main

import (
	"bufio"
	"context"
	"errors"
	"io"
)

var errInputCanceled = errors.New("Canceled.")

// Foreground commands exit when their context is canceled. A blocking stdin
// read on a terminal or pipe does not otherwise notice signal.NotifyContext.
// The buffered result lets the one outstanding reader finish without waiting
// for the caller if it receives input before the command process exits.
func readInput[T any](ctx context.Context, read func() (T, error)) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	type result struct {
		value T
		err   error
	}
	done := make(chan result, 1)
	go func() { value, err := read(); done <- result{value, err} }()
	select {
	case <-ctx.Done():
		return zero, ctx.Err()
	case got := <-done:
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		return got.value, got.err
	}
}

func readPromptLine(ctx context.Context, reader *bufio.Reader) (string, error) {
	line, err := readInput(ctx, func() (string, error) { return reader.ReadString('\n') })
	if errors.Is(err, context.Canceled) || errors.Is(err, io.EOF) {
		return "", errInputCanceled
	}
	return line, err
}
