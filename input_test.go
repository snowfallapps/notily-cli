package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

func TestPromptCancellationUnblocksInput(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r, w := io.Pipe()
	defer r.Close()
	defer w.Close()
	result := make(chan error, 1)
	go func() { _, err := readPromptLine(ctx, bufio.NewReader(r)); result <- err }()
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, errInputCanceled) {
			t.Fatalf("got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("prompt blocked after cancellation")
	}
}

func TestPipedInputCancellationAndPromptEOF(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r, w := io.Pipe()
	defer r.Close()
	defer w.Close()
	started := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		_, err := readInput(ctx, func() ([]byte, error) { close(started); return io.ReadAll(r) })
		result <- err
	}()
	<-started
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("pipe blocked after cancellation")
	}
	for _, input := range []string{"", "1"} {
		got, err := readPromptLine(context.Background(), bufio.NewReader(strings.NewReader(input)))
		if got != "" || !errors.Is(err, errInputCanceled) {
			t.Fatalf("EOF %q: %q %v", input, got, err)
		}
	}
	reader := bufio.NewReader(strings.NewReader("1,2\ny\n"))
	for _, want := range []string{"1,2\n", "y\n"} {
		got, err := readPromptLine(context.Background(), reader)
		if got != want || err != nil {
			t.Fatalf("got %q %v; want %q", got, err, want)
		}
	}
}
