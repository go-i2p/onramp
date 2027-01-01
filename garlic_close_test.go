package onramp

import (
	"bufio"
	"encoding/base64"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// testSAM is a SAM bridge that can leave SESSION CREATE without an answer, like
// one whose router has no tunnels.
type testSAM struct {
	net.Listener
	creates atomic.Int32
	answer  atomic.Bool
	hello   atomic.Pointer[chan struct{}] // HELLO is answered once it is closed
	waiting atomic.Int32                  // connections that wait for that
}

func newTestSAM(t *testing.T) *testSAM {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	s := &testSAM{Listener: l}
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go s.serve(conn)
		}
	}()
	return s
}

func (s *testSAM) serve(conn net.Conn) {
	defer conn.Close()
	encode := func(b []byte) string {
		return strings.NewReplacer("+", "-", "/", "~").Replace(base64.StdEncoding.EncodeToString(b))
	}
	destination := make([]byte, 391)
	copy(destination[384:], []byte{5, 0, 4, 0, 7, 0, 4})
	private := encode(append(destination, make([]byte, 288)...))
	for lines := bufio.NewScanner(conn); lines.Scan(); {
		switch {
		case strings.HasPrefix(lines.Text(), "HELLO"):
			if hello := s.hello.Load(); hello != nil {
				s.waiting.Add(1)
				<-*hello
			}
			fmt.Fprint(conn, "HELLO REPLY RESULT=OK VERSION=3.3\n")
		case strings.HasPrefix(lines.Text(), "DEST GENERATE"):
			fmt.Fprintf(conn, "DEST REPLY PUB=%s PRIV=%s\n", encode(destination), private)
		case strings.HasPrefix(lines.Text(), "SESSION CREATE"):
			s.creates.Add(1)
			if s.answer.Load() {
				fmt.Fprintf(conn, "SESSION STATUS RESULT=OK DESTINATION=%s\n", private)
			}
		}
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(time.Minute); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("timeout: ", what)
		}
	}
}

func newTestGarlic(t *testing.T, sam *testSAM) *Garlic {
	t.Helper()
	path := I2P_KEYSTORE_PATH
	I2P_KEYSTORE_PATH = t.TempDir()
	t.Cleanup(func() { I2P_KEYSTORE_PATH = path })
	g, err := NewGarlic("test", sam.Addr().String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// Close must end the creation of a session, and not wait for one that a dial
// starts after that.
func TestCloseWhileDialsWaitForSession(t *testing.T) {
	sam := newTestSAM(t)
	g := newTestGarlic(t, sam)

	failed := make(chan error, 2)
	go func() {
		_, err := g.Primary()
		failed <- err
	}()
	waitFor(t, "the session should be asked for", func() bool { return sam.creates.Load() == 1 })
	go func() {
		_, err := g.setupStreamSubSession()
		failed <- err
	}()
	waitFor(t, "the dial should wait with the lock", func() bool {
		if g.streamSubsMu.TryLock() {
			g.streamSubsMu.Unlock()
			return false
		}
		return true
	})

	closed := make(chan struct{})
	go func() {
		defer close(closed)
		_ = g.Close()
	}()
	select {
	case <-closed:
	case <-time.After(20 * time.Second):
		t.Fatalf("Close waits for a session, the bridge was asked for %d", sam.creates.Load())
	}
	for range 2 {
		if err := <-failed; err == nil {
			t.Error("got a session although the tunnel was closed")
		}
	}
	if n := sam.creates.Load(); n != 1 {
		t.Errorf("the bridge was asked for %d sessions, want 1", n)
	}

	// The tunnel can be used again.
	sam.answer.Store(true)
	if _, err := g.Primary(); err != nil {
		t.Errorf("no session after Close: %v", err)
	}
	_ = g.Close()
}

// A session that is still connecting when Close is done must not be created.
func TestCloseWhileConnecting(t *testing.T) {
	sam := newTestSAM(t)
	sam.answer.Store(true)
	g := newTestGarlic(t, sam)
	if _, err := g.Keys(); err != nil {
		t.Fatal(err)
	}

	hello := make(chan struct{})
	sam.hello.Store(&hello)
	failed := make(chan error, 1)
	go func() {
		_, err := g.Primary()
		failed <- err
	}()
	waitFor(t, "the session should connect", func() bool { return sam.waiting.Load() == 1 })
	_ = g.Close()
	close(hello)
	if err := <-failed; err == nil {
		t.Error("got a session although the tunnel was closed")
	}
	if n := sam.creates.Load(); n != 0 {
		t.Errorf("the bridge was asked for %d sessions, want none", n)
	}
}
