package replay

import (
	"context"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"
)

// The gate ends once no address answers, a refused one included, and names an address that answers past its time.
func TestTheIsolationGateWaitsUntilNoAddressAnswers(t *testing.T) {
	open := answering(t)
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	refused := closed.Addr().String()
	_ = closed.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if got := waitIsolated(ctx, []string{refused}, 100*time.Millisecond, 10*time.Millisecond); got != "" {
		t.Fatalf("a refused address answered: %s", got)
	}
	short, cancelShort := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelShort()
	if got := waitIsolated(short, []string{refused, open.Addr().String()}, 100*time.Millisecond, 10*time.Millisecond); got != open.Addr().String() {
		t.Fatalf("the open address: %q", got)
	}
	// a round that the gate's time cuts short proves nothing: the gate fails closed, whatever the dial was doing
	for range 20 {
		cut, cancelCut := context.WithTimeout(context.Background(), 5*time.Millisecond)
		got := waitIsolated(cut, []string{open.Addr().String()}, time.Second, 10*time.Millisecond)
		cancelCut()
		if got == "" {
			t.Fatal("a round cut short counted as isolated")
		}
	}
	// the address stops answering while the gate waits: it ends then
	later, cancelLater := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelLater()
	go func() {
		time.Sleep(200 * time.Millisecond)
		_ = open.Close()
	}()
	if got := waitIsolated(later, []string{open.Addr().String()}, 100*time.Millisecond, 10*time.Millisecond); got != "" {
		t.Fatalf("still answering: %s", got)
	}
}

func TestEngineIsolatedEndsWithItsVerdict(t *testing.T) {
	open := answering(t)
	if code := EngineIsolated([]string{"--address", open.Addr().String(), "--timeout", "300ms"}); code != 1 {
		t.Fatalf("an answering address: exit %d", code)
	}
	addr := open.Addr().String()
	_ = open.Close()
	if code := EngineIsolated([]string{"--address", addr, "--timeout", "5s"}); code != 0 {
		t.Fatalf("a refused address: exit %d", code)
	}
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	if code := EngineIsolated([]string{"--kubernetes-service"}); code != 1 {
		t.Fatalf("no Service in the environment: exit %d", code)
	}
	if code := EngineIsolated(nil); code != 1 {
		t.Fatalf("no address: exit %d", code)
	}
}

// answering is a listener that takes every connection and closes it, as a server that answers does: one that took none
// would stop answering once its backlog is full.
func answering(t *testing.T) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	return l
}

// A wrong option of the gate says so on standard error, which its Pod's log keeps.
func TestTheIsolationGateNamesAWrongOption(t *testing.T) {
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	previous := os.Stderr
	os.Stderr = write
	code := EngineIsolated([]string{"--nonsense"})
	os.Stderr = previous
	write.Close()
	said, err := io.ReadAll(read)
	if err != nil || code != 2 || !strings.Contains(string(said), "not defined: -nonsense") {
		t.Errorf("exit %d, %q, %v", code, said, err)
	}
}
