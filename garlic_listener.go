//go:build !gen
// +build !gen

package onramp

import (
	"net"
	"sync"
	"time"

	"github.com/go-i2p/go-sam-go/primary"
)

const (
	// sessionEndDelay is how long after a failed Accept the end of the session
	// may be noticed.
	sessionEndDelay = 500 * time.Millisecond

	// maxListenDelay is the longest pause between attempts to listen again.
	maxListenDelay = 10 * time.Second
)

// garlicListener accepts streams of a Garlic. When the SAM bridge closes the
// session, it listens again in a new session with the same keys.
type garlicListener struct {
	garlic *Garlic
	closes int64 // garlic.closes when the listener was created
	done   chan struct{}

	replaceMu sync.Mutex // held while listening again

	mu     sync.Mutex // guards the fields below
	sub    *primary.StreamSubSession
	inner  net.Listener
	closed bool
}

func newGarlicListener(g *Garlic) (*garlicListener, error) {
	l := &garlicListener{garlic: g, closes: g.closes.Load(), done: make(chan struct{})}
	if _, err := l.listen(); err != nil {
		return nil, err
	}
	return l, nil
}

// listen uses the current session of the Garlic, or a new one if the bridge
// closed it. It reports whether that is another session than before.
func (l *garlicListener) listen() (bool, error) {
	sub, err := l.garlic.setupStreamSubSession()
	if err != nil {
		return false, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if sub == l.sub || l.closed {
		return false, nil
	}
	inner, err := sub.Listen()
	if err != nil {
		return false, err
	}
	l.sub, l.inner = sub, inner
	return true, nil
}

func (l *garlicListener) current() net.Listener {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.inner
}

// Accept waits for the next stream. A closed session is not an error, Accept
// continues to wait in the new one.
func (l *garlicListener) Accept() (net.Conn, error) {
	for {
		inner := l.current()
		conn, err := inner.Accept()
		if err == nil || !l.replace(inner) {
			return conn, err
		}
	}
}

// replace listens again if the session of old was closed by the bridge. It tries
// until it succeeds or the listener is closed, and reports whether it did.
func (l *garlicListener) replace(old net.Listener) bool {
	l.replaceMu.Lock()
	defer l.replaceMu.Unlock()

	start := time.Now()
	for delay := sessionEndDelay / 10; l.current() == old; delay = min(2*delay, maxListenDelay) {
		if l.isClosed() {
			return false
		}
		replaced, err := l.listen()
		switch {
		case replaced:
			log.WithField("name", l.garlic.getName()).Info("Listening again in a new session")
			return true
		case err != nil:
			log.WithError(err).WithField("name", l.garlic.getName()).Warn("Failed to listen again")
		case time.Since(start) > sessionEndDelay:
			return false
		}
		select {
		case <-l.done:
		case <-time.After(delay):
		}
	}
	return true
}

func (l *garlicListener) isClosed() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.closed || l.garlic.closes.Load() != l.closes
}

// Close stops listening. The session stays open.
func (l *garlicListener) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	l.closed = true
	close(l.done)
	return l.inner.Close()
}

// Addr returns the I2P address of the listener.
func (l *garlicListener) Addr() net.Addr {
	return l.current().Addr()
}
