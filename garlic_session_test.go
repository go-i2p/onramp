//go:build !gen
// +build !gen

package onramp

import (
	"bufio"
	"fmt"
	"io"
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
		idle := idle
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

// newClosableRelay forwards connections to a bridge until closeAll is called,
// which closes those that are open.
func newClosableRelay(t *testing.T, bridge string) (address string, closeAll func()) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	var mu sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			in, err := listener.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", bridge)
			if err != nil {
				_ = in.Close()
				continue
			}
			mu.Lock()
			conns = append(conns, in, out)
			mu.Unlock()
			go func() { _, _ = io.Copy(in, out) }()
			go func() { _, _ = io.Copy(out, in) }()
		}
	}()
	return listener.Addr().String(), func() {
		mu.Lock()
		defer mu.Unlock()
		for _, conn := range conns {
			_ = conn.Close()
		}
		conns = nil
	}
}

// TestStreamSessionAfterBridgeClosedIt verifies that a new session with the same
// keys is created after the bridge closed the first, and only then.
func TestStreamSessionAfterBridgeClosedIt(t *testing.T) {
	bridge, _ := newSessionBridge(t, time.Minute, 0)
	address, closeAll := newClosableRelay(t, bridge)
	garlic := newSessionTestGarlic(t, address)

	for name, setup := range map[string]func() (any, error){
		"default":   func() (any, error) { return garlic.setupStreamSubSession() },
		"with port": func() (any, error) { return garlic.setupStreamSubSessionWithPorts(1234, 80) },
	} {
		t.Run(name, func(t *testing.T) {
			first, err := setup()
			if err != nil {
				t.Fatal(err)
			}
			keys, session := garlic.ServiceKeys.Address, garlic.primary
			if again, err := setup(); err != nil || again != first || garlic.primary != session {
				t.Fatalf("an open session should be used again (error %v)", err)
			}

			closeAll()
			time.Sleep(50 * time.Millisecond)

			second, err := setup()
			if err != nil {
				t.Fatal(err)
			}
			if second == first || garlic.primary == session {
				t.Error("the closed session is still in use")
			}
			if garlic.ServiceKeys.Address != keys {
				t.Error("the new session has other keys")
			}
		})
	}
}

// TestClosedByPeerAnswersPing verifies that a PING of the bridge is answered and
// not taken for a closed connection.
func TestClosedByPeerAnswersPing(t *testing.T) {
	bridge, conn := net.Pipe()
	defer func() { _ = conn.Close() }()

	reply := make(chan string, 1)
	go func() {
		_, _ = fmt.Fprint(bridge, "PING 123\n")
		line, _ := bufio.NewReader(bridge).ReadString('\n')
		reply <- line
	}()
	for start := time.Now(); len(reply) == 0; {
		if closedByPeer(conn) {
			t.Fatal("the connection is open")
		}
		if time.Since(start) > 5*time.Second {
			t.Fatal("no reply")
		}
	}
	if got := <-reply; got != "PONG 123\n" {
		t.Errorf("got %q, want PONG 123", got)
	}

	_ = bridge.Close()
	if !closedByPeer(conn) {
		t.Error("the connection is closed")
	}
}
