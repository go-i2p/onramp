//go:build !gen
// +build !gen

package onramp

import (
	"bufio"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// newSessionBridge starts a SAM bridge that closes connections which send
// nothing for the given time, and rejects the first sessions it is asked for.
func newSessionBridge(t *testing.T, idle time.Duration, reject int32) (string, *atomic.Int32) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	sessions := new(atomic.Int32)
	serve := func(conn net.Conn) {
		defer func() { _ = conn.Close() }()
		lines := bufio.NewScanner(conn)
		for {
			_ = conn.SetReadDeadline(time.Now().Add(idle))
			if !lines.Scan() {
				_, _ = fmt.Fprint(conn, "SESSION STATUS RESULT=I2P_ERROR MESSAGE=\"no command received\"\n")
				return
			}
			switch line := lines.Text(); {
			case strings.HasPrefix(line, "HELLO"):
				_, _ = fmt.Fprint(conn, "HELLO REPLY RESULT=OK VERSION=3.3\n")
			case strings.HasPrefix(line, "DEST GENERATE"):
				_, _ = fmt.Fprint(conn, "DEST REPLY PUB=public PRIV=private\n")
			case sessions.Add(1) <= reject:
				_, _ = fmt.Fprint(conn, "SESSION STATUS RESULT=I2P_ERROR MESSAGE=\"not ready\"\n")
				return
			default:
				_, _ = fmt.Fprint(conn, "SESSION STATUS RESULT=OK DESTINATION=private\n")
				idle = time.Minute
			}
		}
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go serve(conn)
		}
	}()
	return listener.Addr().String(), sessions
}

func newSessionTestGarlic(t *testing.T, address string) *Garlic {
	t.Helper()
	keystore := I2P_KEYSTORE_PATH
	I2P_KEYSTORE_PATH = t.TempDir()
	t.Cleanup(func() { I2P_KEYSTORE_PATH = keystore })

	garlic, err := NewGarlic("session-test", address, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = garlic.Close() })
	return garlic
}

// TestPrimaryAfterIdle verifies that a session can be created after the bridge
// closed the idle connection from NewGarlic.
func TestPrimaryAfterIdle(t *testing.T) {
	address, _ := newSessionBridge(t, 50*time.Millisecond, 0)
	garlic := newSessionTestGarlic(t, address)
	time.Sleep(200 * time.Millisecond)

	if _, err := garlic.Primary(); err != nil {
		t.Fatal(err)
	}
}

// TestPrimaryAfterError verifies that a failed session does not prevent the next
// attempt.
func TestPrimaryAfterError(t *testing.T) {
	address, _ := newSessionBridge(t, time.Minute, 1)
	garlic := newSessionTestGarlic(t, address)

	if _, err := garlic.Primary(); err == nil {
		t.Fatal("the bridge rejects the first session")
	}
	if _, err := garlic.Primary(); err != nil {
		t.Fatal(err)
	}
}

// TestPrimaryConcurrent verifies that requests at the same time share one
// session.
func TestPrimaryConcurrent(t *testing.T) {
	address, sessions := newSessionBridge(t, time.Minute, 0)
	garlic := newSessionTestGarlic(t, address)

	var wg sync.WaitGroup
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := garlic.Primary(); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if got := sessions.Load(); got != 1 {
		t.Errorf("got %d sessions, want 1", got)
	}
}
