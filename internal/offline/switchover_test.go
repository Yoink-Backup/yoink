package offline

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"time"
)

// Ctrl-C or SIGTERM at a confirmation prompt ends the prompt with the context's error, which interrupts the run
// there, instead of leaving it waiting for a line that never comes.
func TestASignalEndsAConfirmationPrompt(t *testing.T) {
	r, w := io.Pipe()
	defer w.Close()
	ctx, cancel := context.WithCancel(context.Background())
	var out bytes.Buffer
	term := &terminal{in: bufio.NewReader(r), out: &out, who: "a person"}
	done := make(chan error, 1)
	go func() {
		_, err := term.Confirm(ctx, "restore.release", "Run it?", nil, "sw-1")
		done <- err
	}()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("the prompt ended with %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the prompt still waits after the signal")
	}
}
