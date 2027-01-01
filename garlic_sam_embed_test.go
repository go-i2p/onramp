package onramp

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/go-i2p/go-sam-bridge/lib/embedding"
)

// testBridge is a bridge whose start is up to the test.
type testBridge struct {
	embedding.Lifecycle
	start func() error
}

func (b testBridge) Start(context.Context) error { return b.start() }

// freeAddr returns an address that nothing listens on.
func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func listen(t *testing.T, addr string) {
	l, err := net.Listen("tcp", addr)
	if err != nil {
		t.Error(err)
		return
	}
	t.Cleanup(func() { l.Close() })
}

func TestStartSAMBridgeFails(t *testing.T) {
	want := errors.New("port in use")
	result := make(chan error, 1)
	addr := freeAddr(t)
	go func() {
		result <- startSAMBridge(testBridge{start: func() error { return want }}, addr, freeAddr(t), time.Hour)
	}()
	select {
	case err := <-result:
		if !errors.Is(err, want) {
			t.Errorf("got %v, want the error of the bridge", err)
		}
	case <-time.After(time.Minute):
		t.Fatal("still waiting for a bridge that failed to start")
	}
}

// A slow router isn't a failed one.
func TestStartSAMBridgeSlow(t *testing.T) {
	addr := freeAddr(t)
	opened := make(chan struct{})
	bridge := testBridge{start: func() error {
		time.Sleep(300 * time.Millisecond)
		time.AfterFunc(300*time.Millisecond, func() {
			defer close(opened)
			listen(t, addr)
		})
		return nil
	}}
	if err := startSAMBridge(bridge, addr, freeAddr(t), time.Minute); err != nil {
		t.Error(err)
	}
	<-opened
}

func TestStartSAMBridgeOfAnotherProgram(t *testing.T) {
	addr := freeAddr(t)
	bridge := testBridge{start: func() error {
		listen(t, addr)
		return errors.New("port in use")
	}}
	if err := startSAMBridge(bridge, addr, freeAddr(t), time.Minute); err != nil {
		t.Error(err)
	}
}

// Another program that starts at the same time has opened the port of its router
// first, and opens the one of its bridge a bit later.
func TestStartSAMBridgeOfAnotherProgramLater(t *testing.T) {
	addr, i2cpAddr := freeAddr(t), freeAddr(t)
	opened := make(chan struct{})
	bridge := testBridge{start: func() error {
		listen(t, i2cpAddr)
		time.AfterFunc(500*time.Millisecond, func() {
			defer close(opened)
			listen(t, addr)
		})
		return errors.New("I2CP port in use")
	}}
	if err := startSAMBridge(bridge, addr, i2cpAddr, time.Minute); err != nil {
		t.Error(err)
	}
	<-opened
}
