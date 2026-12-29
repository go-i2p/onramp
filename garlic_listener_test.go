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

// newAcceptBridge starts a SAM bridge with STREAM ACCEPT. visit sends a stream
// with the given text to everybody who is waiting. closeAll closes all
// connections, and has the bridge reject the next session.
func newAcceptBridge(t *testing.T) (address string, sessions *atomic.Int32, visit func(string), closeAll func()) {
	t.Helper()
	bridge, sessions := newSessionBridge(t, time.Minute, 0)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	var mu sync.Mutex
	var conns, waiting []net.Conn
	serve := func(in, out net.Conn) {
		lines := bufio.NewScanner(in)
		for lines.Scan() {
			if strings.HasPrefix(lines.Text(), "STREAM ACCEPT") {
				if sessions.Load() < 1 {
					_, _ = fmt.Fprint(in, "STREAM STATUS RESULT=INVALID_ID\n")
					_ = in.Close()
					return
				}
				_, _ = fmt.Fprint(in, "STREAM STATUS RESULT=OK\n")
				mu.Lock()
				waiting = append(waiting, in)
				mu.Unlock()
				return
			}
			_, _ = fmt.Fprintln(out, lines.Text())
		}
		_ = out.Close()
	}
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
			go serve(in, out)
		}
	}()
	visit = func(text string) {
		mu.Lock()
		defer mu.Unlock()
		for _, conn := range waiting {
			_, _ = fmt.Fprintf(conn, "%s\n%s\n", strings.Repeat("A", 516), text)
		}
		waiting = nil
	}
	closeAll = func() {
		mu.Lock()
		defer mu.Unlock()
		for _, conn := range conns {
			_ = conn.Close()
		}
		conns, waiting = nil, nil
		sessions.Store(-1)
	}
	return listener.Addr().String(), sessions, visit, closeAll
}

// acceptAll sends the first line of each stream, and closes the channel when
// Accept fails.
func acceptAll(listener net.Listener) <-chan string {
	lines := make(chan string, 100)
	go func() {
		defer close(lines)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			line, _ := bufio.NewReader(conn).ReadString('\n')
			_ = conn.Close()
			lines <- strings.TrimSpace(line)
		}
	}()
	return lines
}

// waitForVisit visits until the stream with the given text arrives.
func waitForVisit(t *testing.T, lines <-chan string, visit func(string), text string) {
	t.Helper()
	for deadline := time.After(5 * time.Second); ; {
		visit(text)
		select {
		case line, ok := <-lines:
			if !ok {
				t.Fatal("Accept failed")
			}
			if line == text {
				return
			}
		case <-deadline:
			t.Fatalf("no stream %q", text)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// TestListenerAfterBridgeClosedSession verifies that a listener accepts streams
// again after the bridge closed its session, also if the first attempt to create
// a new one fails.
func TestListenerAfterBridgeClosedSession(t *testing.T) {
	address, _, visit, closeAll := newAcceptBridge(t)
	garlic := newSessionTestGarlic(t, address)
	listener, err := garlic.ListenStream()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	addr := listener.Addr().String()

	lines := acceptAll(listener)
	waitForVisit(t, lines, visit, "first")

	closeAll()
	waitForVisit(t, lines, visit, "second")
	if got := listener.Addr().String(); got != addr {
		t.Errorf("the address changed from %s to %s", addr, got)
	}

	closeAll()
	waitForVisit(t, lines, visit, "third")
}

// TestListenerClose verifies that Accept fails after the listener or the Garlic
// is closed, and that this doesn't create another session.
func TestListenerClose(t *testing.T) {
	for name, closeIt := range map[string]func(*Garlic, net.Listener){
		"listener": func(_ *Garlic, listener net.Listener) { _ = listener.Close() },
		"garlic":   func(garlic *Garlic, _ net.Listener) { _ = garlic.Close() },
	} {
		t.Run(name, func(t *testing.T) {
			address, sessions, visit, _ := newAcceptBridge(t)
			garlic := newSessionTestGarlic(t, address)
			listener, err := garlic.ListenStream()
			if err != nil {
				t.Fatal(err)
			}
			lines := acceptAll(listener)
			waitForVisit(t, lines, visit, "hello")
			before := sessions.Load()

			closeIt(garlic, listener)
			for deadline := time.After(5 * time.Second); ; {
				select {
				case _, ok := <-lines:
					if ok {
						continue
					}
				case <-deadline:
					t.Fatal("Accept is still waiting")
				}
				break
			}
			if got := sessions.Load(); got != before {
				t.Errorf("got %d sessions, want %d", got, before)
			}
		})
	}
}
