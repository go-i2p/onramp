//go:build !gen
// +build !gen

package onramp

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/go-i2p/go-sam-bridge/lib/embedding"
	sam3 "github.com/go-i2p/go-sam-go"
	"github.com/go-i2p/go-sam-go/common"
	"github.com/go-i2p/go-sam-go/primary"
	"github.com/go-i2p/i2pkeys"
	"github.com/go-i2p/logger"
	"github.com/go-i2p/onramp/hybrid1"
	"github.com/go-i2p/onramp/hybrid2"
)

// Garlic is a ready-made I2P streaming manager. Once initialized it always
// has a valid I2PKeys and uses SAMv3.3 PRIMARY sessions for efficient tunnel sharing.
//
// The struct uses PRIMARY sessions with subsessions, allowing multiple connection types
// (stream and datagram) to share the same I2P tunnels, reducing resource overhead.
type Garlic struct {
	*embedding.Bridge
	// PRIMARY session fields (SAMv3.3+)
	// These enable efficient tunnel sharing across multiple subsessions
	primary            *primary.PrimarySession                       // Master session managing shared tunnels
	streamSub          *primary.StreamSubSession                     // Stream subsession for TCP-like connections
	streamSubsByPort   map[streamPortTuple]*primary.StreamSubSession // Port-specific stream subsessions keyed by FROM_PORT/TO_PORT
	persistentFromPort int                                           // Lazily selected local virtual port reused across DialToPort calls without explicit FROM_PORT
	streamSubsMu       sync.Mutex                                    // Guards the subsessions, and reads from the PRIMARY session's connection
	samMu              sync.Mutex                                    // Guards SAM and the creation of the PRIMARY session
	connMu             sync.Mutex                                    // Guards primary, and changes of SAM, so that Close needn't wait for samMu
	closing            int                                           // Counts running calls of Close, which allow no new sessions. Guarded by connMu
	closeCount         int                                           // Counts all calls of Close. Guarded by connMu
	closedSAM          *sam3.SAM                                     // The connection that Close has closed last. Guarded by connMu
	hybrid2Sub         *hybrid2.HybridSession                        // Hybrid2 session for efficient datagram messaging
	hybrid1Sub         *hybrid1.Hybrid1Session                       // Hybrid1 session for i2pd-compatible datagrams

	// Common fields
	ServiceKeys *i2pkeys.I2PKeys
	*sam3.SAM
	name        string
	addr        string
	opts        []string
	samUser     string
	samPassword string
	AddrMode    int
	TorrentMode bool
}

var (
	newSAMSession         = sam3.NewSAM
	newSAMSessionWithAuth = func(address, user, password string) (*sam3.SAM, error) {
		commonSAM, err := common.NewSAMWithAuth(address, user, password)
		if err != nil {
			return nil, err
		}
		return &sam3.SAM{SAM: commonSAM}, nil
	}
)

func createSAMSession(address, user, password string) (*sam3.SAM, error) {
	if user != "" || password != "" {
		return newSAMSessionWithAuth(address, user, password)
	}
	return newSAMSession(address)
}

// Hybrid mode constants for selecting datagram protocol version.
const (
	// HYBRID_MODE_V1 selects i2pd-compatible datagram protocol.
	// Use this mode for interoperability with i2pd-based applications.
	HYBRID_MODE_V1 = hybrid1.HYBRID_MODE_V1

	// HYBRID_MODE_V2 selects Go-native SAM datagram protocol (default).
	// This is the recommended mode for Go-to-Go communication.
	HYBRID_MODE_V2 = hybrid1.HYBRID_MODE_V2
)

// I2P datagram constants.
const (
	// I2P_UDP_MAX_MTU is the maximum MTU for I2P UDP datagrams (64KB).
	I2P_UDP_MAX_MTU = hybrid1.I2P_UDP_MAX_MTU
)

// Address mode constants.
const (
	DEST_BASE32           = 0
	DEST_HASH             = 1
	DEST_HASH_BYTES       = 2
	DEST_BASE32_TRUNCATED = 3
	DEST_BASE64           = 4
	DEST_BASE64_BYTES     = 5
)

type streamPortTuple struct {
	from int
	to   int
}

func (g *Garlic) Network() string {
	if g.streamSub != nil {
		return "i2p-stream"
	}
	if g.hybrid2Sub != nil {
		return "i2p-hybrid2"
	}
	if g.hybrid1Sub != nil {
		return "i2p-hybrid1"
	}
	return "i2p-datagram"
}

func (g *Garlic) addrString(addr string) string {
	if g.TorrentMode {
		return addr + ".i2p"
	}
	return addr
}

func (g *Garlic) String() string {
	// Guard against nil ServiceKeys - can occur on uninitialized Garlic instances
	// before Listen() or Dial() has been called to establish keys
	if g.ServiceKeys == nil {
		return ""
	}
	var r string
	switch g.AddrMode {
	case DEST_HASH:
		r = g.ServiceKeys.Address.DestHash().Hash()
	case DEST_HASH_BYTES:
		hash := g.ServiceKeys.Address.DestHash()
		r = string(hash[:])
	case DEST_BASE32_TRUNCATED:
		r = strings.TrimSuffix(g.ServiceKeys.Address.Base32(), ".b32.i2p")
	case DEST_BASE32:
		r = g.ServiceKeys.Address.Base32()
	case DEST_BASE64:
		r = g.ServiceKeys.Address.Base64()
	case DEST_BASE64_BYTES:
		bytes, _ := g.ServiceKeys.Address.ToBytes()
		r = string(bytes)
	default:
		r = g.ServiceKeys.Address.DestHash().Hash()
	}
	return g.addrString(r)
}

func (g *Garlic) getName() string {
	if g.name == "" {
		return "onramp-garlic"
	}
	return g.name
}

func (g *Garlic) getAddr() string {
	if g.addr == "" {
		return SAM_ADDR
	}
	return g.addr
}

func (g *Garlic) getOptions() []string {
	if g.opts == nil {
		return OPT_DEFAULTS
	}
	return g.opts
}

// getStreamSubID returns a unique ID for the stream subsession.
// The ID is based on the tunnel name to ensure uniqueness while remaining
// predictable for debugging purposes.
func (g *Garlic) getStreamSubID() string {
	return g.getName() + "-stream"
}

// getHybrid2ID returns a unique ID for the hybrid2 session.
// The ID is based on the tunnel name to ensure uniqueness while remaining
// predictable for debugging purposes.
func (g *Garlic) getHybrid2ID() string {
	return g.getName() + "-hybrid2"
}

// errClosing is returned for sessions that are created during Close.
var errClosing = fmt.Errorf("the tunnel is closing: %w", net.ErrClosed)

// connect opens a new connection to the SAM bridge, unless Close runs meanwhile.
// If Close starts later, it closes the connection. The caller holds samMu.
func (g *Garlic) connect() error {
	g.connMu.Lock()
	closeCount := g.closeCount
	g.connMu.Unlock()
	sam, err := createSAMSession(g.getAddr(), g.samUser, g.samPassword)
	g.connMu.Lock()
	defer g.connMu.Unlock()
	if err == nil && (g.closing > 0 || g.closeCount != closeCount) {
		_ = sam.Close()
		sam, err = nil, errClosing
	}
	if err != nil {
		sam = nil
	}
	g.SAM = sam
	return err
}

func (g *Garlic) getPrimary() *primary.PrimarySession {
	g.connMu.Lock()
	defer g.connMu.Unlock()
	return g.primary
}

// keepPrimary stores a new PRIMARY session, unless Close has closed its
// connection meanwhile. The caller holds samMu.
func (g *Garlic) keepPrimary(p *primary.PrimarySession) error {
	g.connMu.Lock()
	defer g.connMu.Unlock()
	if g.SAM == g.closedSAM {
		_ = p.Close()
		return errClosing
	}
	g.primary = p
	return nil
}

func (g *Garlic) samSession() (*sam3.SAM, error) {
	g.samMu.Lock()
	defer g.samMu.Unlock()
	if g.SAM == nil {
		log.WithField("address", g.getAddr()).Debug("Creating new SAM session")
		if err := g.connect(); err != nil {
			log.WithError(err).Error("Failed to create SAM session")
			return nil, fmt.Errorf("onramp samSession: %v", err)
		}
		log.Debug("SAM session created successfully")
	}
	return g.SAM, nil
}

// setupPrimarySession creates or returns the existing PRIMARY session.
// This method uses SAMv3.3 PRIMARY session functionality to enable efficient
// tunnel sharing across multiple subsessions. The PRIMARY session is created
// with Ed25519 (signature type 7) for modern cryptography.
//
// PRIMARY session creation takes 2-5 minutes for I2P tunnel establishment.
// This method should be called early in the initialization process to front-load
// the tunnel setup overhead. Subsessions created later will attach to these
// tunnels nearly instantly.
//
// Returns the PRIMARY session or an error if creation fails.
func (g *Garlic) setupPrimarySession() (*primary.PrimarySession, error) {
	g.samMu.Lock()
	defer g.samMu.Unlock()
	session := g.getPrimary()
	if session == nil {
		log.WithField("name", g.getName()).Debug("Setting up PRIMARY session")

		// Get or generate I2P keys
		var err error
		g.ServiceKeys, err = g.Keys()
		if err != nil {
			log.WithError(err).Error("Failed to get keys for PRIMARY session")
			return nil, fmt.Errorf("onramp setupPrimarySession: %v", err)
		}

		log.WithField("address", g.ServiceKeys.Address.Base32()).Debug("Creating PRIMARY session with keys")

		// SAM bridges close connections that are idle or that failed to create a
		// session, so the one from before can't be used.
		if g.SAM != nil {
			_ = g.SAM.Close()
		}
		if err = g.connect(); err != nil {
			log.WithError(err).Error("Failed to connect for PRIMARY session")
			return nil, fmt.Errorf("onramp setupPrimarySession: %v", err)
		}

		// Create PRIMARY session with Ed25519 signature type (type 7)
		// This provides modern cryptography and is the recommended default
		// sam3.SAM.NewPrimarySession returns *primary.PrimarySession
		session, err = g.SAM.NewPrimarySession(
			g.getName(),
			*g.ServiceKeys,
			g.getOptions(),
		)
		if err != nil {
			log.WithError(err).Error("Failed to create PRIMARY session")
			return nil, fmt.Errorf("onramp setupPrimarySession: %v", err)
		}

		if err := g.keepPrimary(session); err != nil {
			return nil, fmt.Errorf("onramp setupPrimarySession: %v", err)
		}
		log.Debug("PRIMARY session created successfully")
	}
	return session, nil
}

// dropLostSession forgets the PRIMARY session and its subsessions if the SAM
// bridge closed them, so that the next use creates new ones with the same keys.
// The caller holds streamSubsMu.
func (g *Garlic) dropLostSession() {
	g.samMu.Lock()
	defer g.samMu.Unlock()
	session := g.getPrimary()
	if session == nil || g.SAM == nil || !closedByPeer(g.SAM) {
		return
	}
	log.WithField("name", g.getName()).Warn("The SAM bridge closed the PRIMARY session, creating a new one")
	_ = session.Close()
	g.connMu.Lock()
	g.primary = nil
	g.connMu.Unlock()
	g.streamSub = nil
	g.streamSubsByPort = nil
	g.hybrid1Sub = nil
	g.hybrid2Sub = nil
}

// closedByPeer reports whether the other side closed the connection of a session.
// The bridge sends nothing there on its own, except for PING.
func closedByPeer(conn net.Conn) bool {
	defer func() { _ = conn.SetReadDeadline(time.Time{}) }()
	var line []byte
	for buf := make([]byte, 1); ; {
		wait := time.Millisecond
		if len(line) > 0 {
			wait = time.Second
		}
		_ = conn.SetReadDeadline(time.Now().Add(wait))
		if _, err := conn.Read(buf); err != nil {
			return !errors.Is(err, os.ErrDeadlineExceeded)
		}
		if line = append(line, buf[0]); buf[0] != '\n' {
			continue
		}
		if text, ok := strings.CutPrefix(string(line), "PING"); ok {
			_, _ = conn.Write([]byte("PONG" + text))
		}
		line = nil
	}
}

// setupStreamSubSession creates or returns the stream subsession.
// This method creates a stream subsession attached to the PRIMARY session,
// enabling TCP-like reliable connections that share the PRIMARY session's tunnels.
//
// Stream subsessions are created with PORT=0 (any port) by default, which is
// suitable for most applications. The subsession uses the same I2P identity as
// the PRIMARY session but operates independently for connection management.
//
// Returns the stream subsession or an error if creation fails.
func (g *Garlic) setupStreamSubSession() (*primary.StreamSubSession, error) {
	g.streamSubsMu.Lock()
	defer g.streamSubsMu.Unlock()
	g.dropLostSession()
	if g.streamSub == nil {
		log.WithField("name", g.getName()).Debug("Setting up stream subsession")

		// Ensure PRIMARY session exists first
		session, err := g.setupPrimarySession()
		if err != nil {
			return nil, err
		}

		// Create stream subsession with explicit port configuration
		// This is the recommended approach for reliable I2P connections
		// Use explicit ports: any local port (0) and any remote port (0)
		// This ensures proper port allocation for both client and server connections
		g.streamSub, err = session.NewStreamSubSessionWithPort(g.getStreamSubID(), g.getOptions(), 0, 0)
		if err != nil {
			log.WithError(err).Error("Failed to create stream subsession with ports")
			return nil, fmt.Errorf("onramp setupStreamSubSession: %v", err)
		}

		log.Debug("Stream subsession created successfully")
	}
	return g.streamSub, nil
}

func validateSAMVirtualPort(port int) error {
	if port < 0 || port > 65535 {
		return fmt.Errorf("must be in range 0-65535, got %d", port)
	}
	return nil
}

func parseI2PAddrAndVirtualPort(addr string) (string, int, error) {
	if strings.Count(addr, ":") == 0 {
		if !strings.Contains(addr, ".i2p") {
			return "", 0, fmt.Errorf("address %q is not an I2P address (must contain .i2p)", addr)
		}
		return addr, 0, nil
	}

	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return "", 0, fmt.Errorf("invalid address %q: expected I2P destination or destination:port", addr)
	}
	if !strings.Contains(host, ".i2p") {
		return "", 0, fmt.Errorf("address %q is not an I2P address (must contain .i2p)", host)
	}

	port, err := net.LookupPort("tcp", portStr)
	if err != nil {
		return "", 0, fmt.Errorf("invalid destination virtual port %q: %v", portStr, err)
	}
	if err := validateSAMVirtualPort(port); err != nil {
		return "", 0, fmt.Errorf("invalid destination virtual port: %w", err)
	}

	return host, port, nil
}

func randomEphemeralPort() (int, error) {
	const minPort = 1024
	const maxPort = 65535
	rangeSize := maxPort - minPort + 1

	n, err := rand.Int(rand.Reader, big.NewInt(int64(rangeSize)))
	if err != nil {
		return 0, err
	}

	return minPort + int(n.Int64()), nil
}

func (g *Garlic) getOrCreatePersistentFromPort() (int, error) {
	g.streamSubsMu.Lock()
	defer g.streamSubsMu.Unlock()

	if g.persistentFromPort != 0 {
		return g.persistentFromPort, nil
	}

	port, err := randomEphemeralPort()
	if err != nil {
		return 0, err
	}

	g.persistentFromPort = port
	return g.persistentFromPort, nil
}

// setupStreamSubSessionWithPorts creates or returns a stream subsession scoped
// to a specific FROM_PORT/TO_PORT tuple.
func (g *Garlic) setupStreamSubSessionWithPorts(fromPort, toPort int) (*primary.StreamSubSession, error) {
	if fromPort == 0 && toPort == 0 {
		return g.setupStreamSubSession()
	}

	g.streamSubsMu.Lock()
	defer g.streamSubsMu.Unlock()
	g.dropLostSession()

	if existing, ok := g.streamSubsByPort[streamPortTuple{from: fromPort, to: toPort}]; ok {
		return existing, nil
	}

	log.WithFields(logger.Fields{
		"name":      g.getName(),
		"from_port": fromPort,
		"to_port":   toPort,
	}).Debug("Setting up port-specific stream subsession")

	session, err := g.setupPrimarySession()
	if err != nil {
		return nil, err
	}

	subID := fmt.Sprintf("%s-stream-%d-%d", g.getName(), fromPort, toPort)
	sub, err := session.NewStreamSubSessionWithPort(subID, g.getOptions(), fromPort, toPort)
	if err != nil {
		log.WithError(err).WithFields(logger.Fields{
			"subsession_id": subID,
			"from_port":     fromPort,
			"to_port":       toPort,
		}).Error("Failed to create port-specific stream subsession")
		return nil, fmt.Errorf("onramp setupStreamSubSessionWithPorts: %v", err)
	}

	if g.streamSubsByPort == nil {
		g.streamSubsByPort = make(map[streamPortTuple]*primary.StreamSubSession)
	}
	g.streamSubsByPort[streamPortTuple{from: fromPort, to: toPort}] = sub

	return sub, nil
}

// setupHybrid2Session creates or returns the hybrid2 session.
// This method creates a hybrid2 session attached to the PRIMARY session,
// enabling efficient datagram messaging using the 1:499 hybrid protocol.
//
// The hybrid2 protocol sends authenticated datagram2 messages every 500th
// message (for hash-to-address mapping) and uses low-overhead datagram3
// for the remaining 499 messages.
//
// Returns the hybrid2 session or an error if creation fails.
func (g *Garlic) setupHybrid2Session() (*hybrid2.HybridSession, error) {
	if g.hybrid2Sub == nil {
		log.WithField("name", g.getName()).Debug("Setting up hybrid2 session")
		err := g.setupHybridPacketSession("hybrid2 session", func(session *primary.PrimarySession, options []string) error {
			var err error
			g.hybrid2Sub, err = hybrid2.NewHybridSession(session, g.getHybrid2ID(), hybrid2.WithOptions(options))
			if err != nil {
				return fmt.Errorf("onramp setupHybrid2Session: %v", err)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return g.hybrid2Sub, nil
}

// getHybrid1ID returns a unique ID for the hybrid1 session.
func (g *Garlic) getHybrid1ID() string {
	return g.getName() + "-hybrid1"
}

// setupHybridPacketSession ensures PRIMARY exists and initializes a packet session once.
func (g *Garlic) setupHybridPacketSession(setupLabel string, setupFn func(session *primary.PrimarySession, options []string) error) error {
	g.streamSubsMu.Lock()
	defer g.streamSubsMu.Unlock()
	session, err := g.setupPrimarySession()
	if err != nil {
		return err
	}
	subOpts := append(g.getOptions(), "PORT=0")
	if err := setupFn(session, subOpts); err != nil {
		log.WithError(err).Error("Failed to create " + setupLabel)
		return err
	}
	log.WithField("name", g.getName()).Debug(setupLabel + " created successfully")
	return nil
}

// setupHybrid1Session creates or returns the hybrid1 session.
// This method creates a hybrid1 session attached to the PRIMARY session,
// enabling i2pd-compatible datagram messaging.
//
// Hybrid1 is designed for interoperability with i2pd-based applications.
// It wraps SAM3 datagram operations with i2pd-style protocol framing.
//
// Returns the hybrid1 session or an error if creation fails.
func (g *Garlic) setupHybrid1Session() (*hybrid1.Hybrid1Session, error) {
	if g.hybrid1Sub == nil {
		log.WithField("name", g.getName()).Debug("Setting up hybrid1 session")
		err := g.setupHybridPacketSession("hybrid1 session", func(session *primary.PrimarySession, options []string) error {
			var err error
			g.hybrid1Sub, err = hybrid1.NewHybrid1Session(session, g.getHybrid1ID(), hybrid1.WithOptions(options))
			if err != nil {
				return fmt.Errorf("onramp setupHybrid1Session: %v", err)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return g.hybrid1Sub, nil
}

// ensureSAMSession initializes the Garlic SAM connection for a public method.
func (g *Garlic) ensureSAMSession(method, failureMessage string) error {
	var err error
	if _, err = g.samSession(); err != nil {
		log.WithError(err).Error(failureMessage)
		return fmt.Errorf("onramp %s: %v", method, err)
	}
	return nil
}

// listenPacketConn initializes a packet-oriented Garlic session and returns its PacketConn.
func (g *Garlic) listenPacketConn(method, failureMessage, successMessage string, setup func() (net.PacketConn, error)) (net.PacketConn, error) {
	if err := g.ensureSAMSession(method, "Failed to create SAM session for "+failureMessage); err != nil {
		return nil, err
	}
	conn, err := setup()
	if err != nil {
		log.WithError(err).Error(failureMessage)
		return nil, fmt.Errorf("onramp %s: %v", method, err)
	}
	log.Debug(successMessage)
	return conn, nil
}

// NewListener returns a net.Listener for the Garlic structure's I2P keys.
// accepts a variable list of arguments, arguments after the first one are ignored.
func (g *Garlic) NewListener(n, addr string) (net.Listener, error) {
	log.WithFields(logger.Fields{
		"network": n,
		"address": addr,
		"name":    g.getName(),
	}).Debug("Creating new listener")
	listener, err := g.Listen(n)
	if err != nil {
		log.WithError(err).Error("Failed to create listener")
		return nil, err
	}

	log.Debug("Successfully created listener")
	return listener, nil
	// return g.Listen(n)
}

// Listen returns a net.Listener for the Garlic structure's I2P keys.
// accepts a variable list of arguments, arguments after the first one are ignored.
func (g *Garlic) Listen(args ...string) (net.Listener, error) {
	return setupNamedListener(
		args,
		g.getName(),
		"Setting up listener",
		"Failed to create listener",
		"Successfully created listener",
		g.OldListen,
	)
	// return g.OldListen(args...)
}

// OldListen returns a net.Listener for the Garlic structure's I2P keys.
// accepts a variable list of arguments, arguments after the first one are ignored.
func (g *Garlic) OldListen(args ...string) (net.Listener, error) {
	log.WithField("args", args).Debug("Starting OldListen")
	if len(args) > 0 {
		protocol := args[0]
		log.WithField("protocol", protocol).Debug("Checking protocol type")
		// if args[0] == "tcp" || args[0] == "tcp6" || args[0] == "st" || args[0] == "st6" {
		if protocol == "tcp" || protocol == "tcp6" || protocol == "st" || protocol == "st6" {
			log.Debug("Using TCP stream listener")
			return g.ListenStream()
			//} else if args[0] == "udp" || args[0] == "udp6" || args[0] == "dg" || args[0] == "dg6" {
		} else if protocol == "udp" || protocol == "udp6" || protocol == "dg" || protocol == "dg6" {
			log.Debug("Using UDP datagram listener")
			pk, err := g.ListenPacket()
			if err != nil {
				log.WithError(err).Error("Failed to create packet listener")
				return nil, err
			}
			log.Debug("Successfully created datagram session")
			return pk.(*sam3.DatagramSession).Listen()
		}

	}
	log.Debug("No protocol specified, defaulting to stream listener")
	return g.ListenStream()
}

// ListenStream returns a net.Listener for the Garlic structure's I2P keys.
// This method uses PRIMARY sessions with stream subsessions for efficient
// tunnel sharing. Multiple stream connections share the same I2P tunnels,
// reducing resource overhead significantly.
func (g *Garlic) ListenStream() (net.Listener, error) {
	log.Debug("Setting up stream listener")
	if err := g.ensureSAMSession("ListenStream", "Failed to create SAM session for stream listener"); err != nil {
		return nil, err
	}

	// Setup stream subsession (which ensures PRIMARY session exists)
	var err error
	if g.streamSub, err = g.setupStreamSubSession(); err != nil {
		log.WithError(err).Error("Failed to setup stream subsession")
		return nil, fmt.Errorf("onramp ListenStream: %v", err)
	}

	// Create listener from subsession
	log.Debug("Creating new stream listener from subsession")
	listener, err := g.streamSub.StreamSession.Listen()
	if err != nil {
		log.WithError(err).Error("Failed to create stream listener")
		return nil, fmt.Errorf("onramp ListenStream: %v", err)
	}
	log.Debug("Stream listener created successfully")

	return listener, nil
}

// ListenPacket returns a net.PacketConn for the Garlic structure's I2P keys.
// This method now uses the hybrid2 protocol for efficient datagram messaging.
// The hybrid2 session uses a 1:499 ratio of authenticated datagram2 messages
// to low-overhead datagram3 messages, optimizing bandwidth while maintaining
// address resolution capabilities.
func (g *Garlic) ListenPacket() (net.PacketConn, error) {
	log.Debug("Setting up packet connection")
	return g.listenPacketConn(
		"ListenPacket",
		"Failed to setup hybrid2 session",
		"Packet connection successfully established",
		func() (net.PacketConn, error) {
			var err error
			g.hybrid2Sub, err = g.setupHybrid2Session()
			if err != nil {
				return nil, err
			}
			return g.hybrid2Sub.PacketConn(), nil
		},
	)
}

// ListenPacketWithMode returns a net.PacketConn using the specified hybrid mode.
// This allows explicit selection between Hybrid1 (i2pd-compatible) and
// Hybrid2 (Go-native, default) datagram protocols.
//
// Mode options:
//   - HYBRID_MODE_V1: i2pd-compatible datagram protocol for interoperability
//   - HYBRID_MODE_V2: Go-native SAM datagram protocol (default, recommended)
//
// Example usage:
//
//	// Hybrid1 for i2pd compatibility
//	conn, err := garlic.ListenPacketWithMode(HYBRID_MODE_V1)
//
//	// Hybrid2 for optimal Go-to-Go communication
//	conn, err := garlic.ListenPacketWithMode(HYBRID_MODE_V2)
func (g *Garlic) ListenPacketWithMode(mode int) (net.PacketConn, error) {
	log.WithField("mode", mode).Debug("Setting up packet connection with mode")

	switch mode {
	case HYBRID_MODE_V1:
		return g.ListenPacketHybrid1()
	case HYBRID_MODE_V2:
		return g.ListenPacketHybrid2()
	default:
		log.WithField("mode", mode).Warn("Unknown hybrid mode, defaulting to Hybrid2")
		return g.ListenPacketHybrid2()
	}
}

// ListenPacketHybrid1 returns a net.PacketConn using the Hybrid1 protocol.
// Hybrid1 provides i2pd-compatible datagram framing for interoperability
// with i2pd-based applications.
//
// Use this method when:
//   - Communicating with i2pd-based applications
//   - Interoperability with non-Go I2P implementations is required
//   - Matching i2pd's datagram frame structure is necessary
//
// For Go-to-Go communication, prefer ListenPacket() or ListenPacketHybrid2()
// which use the more efficient Hybrid2 protocol.
func (g *Garlic) ListenPacketHybrid1() (net.PacketConn, error) {
	log.Debug("Setting up Hybrid1 packet connection (i2pd-compatible)")
	return g.listenPacketConn(
		"ListenPacketHybrid1",
		"Failed to setup hybrid1 session",
		"Hybrid1 packet connection successfully established",
		func() (net.PacketConn, error) {
			var err error
			g.hybrid1Sub, err = g.setupHybrid1Session()
			if err != nil {
				return nil, err
			}
			return g.hybrid1Sub.PacketConn(), nil
		},
	)
}

// ListenPacketHybrid2 returns a net.PacketConn using the Hybrid2 protocol.
// This is an explicit alias for ListenPacket() and returns the default
// Hybrid2 PacketConn.
//
// Hybrid2 is recommended for Go-to-Go communication and provides:
//   - Optimal performance with native SAM3 datagrams
//   - 1:499 ratio of authenticated to low-overhead messages
//   - Efficient hash-to-destination mapping
//
// This method is equivalent to calling ListenPacket().
func (g *Garlic) ListenPacketHybrid2() (net.PacketConn, error) {
	log.Debug("Setting up Hybrid2 packet connection (Go-native)")
	return g.ListenPacket()
}

// ListenTLS returns a net.Listener for the Garlic structure's I2P keys,
// which also uses TLS either for additional encryption, authentication,
// or browser-compatibility.
func (g *Garlic) ListenTLS(args ...string) (retListener net.Listener, retErr error) {
	log.WithField("args", args).Debug("Starting TLS listener")
	listener, err := g.Listen(args...)
	if err != nil {
		log.WithError(err).Error("Failed to create base listener")
		return nil, err
	}
	defer func() {
		if retErr != nil {
			listener.Close()
		}
	}()
	cert, err := g.TLSKeys()
	if err != nil {
		log.WithError(err).Error("Failed to get TLS keys")
		return nil, fmt.Errorf("onramp ListenTLS: %v", err)
	}
	if len(args) > 0 {
		protocol := args[0]
		log.WithField("protocol", protocol).Debug("Creating TLS listener for protocol")

		// if args[0] == "tcp" || args[0] == "tcp6" || args[0] == "st" || args[0] == "st6" {
		if protocol == "tcp" || protocol == "tcp6" || protocol == "st" || protocol == "st6" {
			log.Debug("Creating TLS stream listener")
			return tls.NewListener(
				listener,
				&tls.Config{
					Certificates: []tls.Certificate{cert},
				},
			), nil
			//} else if args[0] == "udp" || args[0] == "udp6" || args[0] == "dg" || args[0] == "dg6" {
		} else if protocol == "udp" || protocol == "udp6" || protocol == "dg" || protocol == "dg6" {
			log.Debug("Creating TLS datagram listener")
			// Get hybrid2 session
			var err error
			if g.hybrid2Sub, err = g.setupHybrid2Session(); err != nil {
				log.WithError(err).Error("Failed to setup hybrid2 session")
				return nil, fmt.Errorf("onramp ListenTLS: %v", err)
			}
			// Use the underlying datagram2 subsession for Listen() compatibility
			ln, err := g.hybrid2Sub.Datagram2Sub().DatagramSession.Listen()
			if err != nil {
				log.WithError(err).Error("Failed to create datagram listener")
				return nil, err
			}
			return tls.NewListener(
				ln,
				&tls.Config{
					Certificates: []tls.Certificate{cert},
				},
			), nil
		}

	}
	log.Debug("No protocol specified, using stream listener")
	return tls.NewListener(
		listener,
		&tls.Config{
			Certificates: []tls.Certificate{cert},
		},
	), nil
}

// Dial returns a net.Conn for the Garlic structure's I2P keys.
// This method now uses PRIMARY sessions with stream subsessions for efficient
// tunnel sharing. All outbound connections share the same tunnels as the listener.
func (g *Garlic) Dial(net, addr string) (net.Conn, error) {
	return g.DialContext(context.Background(), net, addr)
}

// DialToPort dials an I2P destination using virtual ports.
//
// The remote virtual port is parsed from addr when formatted as "destination:port".
// The local FROM_PORT is optional; when omitted, Garlic lazily selects a random
// local virtual port and reuses it for subsequent DialToPort calls.
func (g *Garlic) DialToPort(network, addr string, fromPort ...int) (net.Conn, error) {
	return g.DialContextToPort(context.Background(), network, addr, fromPort...)
}

// DialContext returns a net.Conn for the Garlic structure's I2P keys with context support.
// This method now uses PRIMARY sessions with stream subsessions for efficient
// tunnel sharing. The context allows cancellation and timeout control.
func (g *Garlic) DialContext(ctx context.Context, net, addr string) (net.Conn, error) {
	log.WithFields(logger.Fields{
		"network": net,
		"address": addr,
	}).Debug("Attempting to dial with context")

	dialAddr, toPort, err := parseI2PAddrAndVirtualPort(addr)
	if err != nil {
		log.WithField("address", addr).Error("Cannot dial non-I2P address with Garlic")
		return nil, fmt.Errorf("onramp DialContext: %v", err)
	}

	// If a virtual destination port is present in addr, route through the
	// virtual-port aware path while preserving this method's signature.
	if toPort != 0 {
		return g.DialContextToPort(ctx, net, addr)
	}

	if _, err = g.samSession(); err != nil {
		log.WithError(err).Error("Failed to create SAM session")
		return nil, fmt.Errorf("onramp DialContext: %v", err)
	}

	// Setup stream subsession instead of old stream session
	streamSub, err := g.setupStreamSubSession()
	if err != nil {
		log.WithError(err).Error("Failed to setup stream subsession")
		return nil, fmt.Errorf("onramp DialContext: %v", err)
	}

	log.Debug("Attempting to establish connection with context")
	conn, err := streamSub.StreamSession.DialContext(ctx, dialAddr)
	if err != nil {
		log.WithError(err).Error("Failed to establish connection")
		return nil, err
	}

	log.Debug("Successfully established connection")
	return conn, nil
}

// DialContextToPort returns a net.Conn for an I2P destination with context support.
//
// The remote virtual port is parsed from addr when formatted as "destination:port".
// An optional local FROM_PORT may be provided via fromPort. If omitted, Garlic
// uses a persistent random local virtual port selected on first use.
func (g *Garlic) DialContextToPort(ctx context.Context, network, addr string, fromPort ...int) (net.Conn, error) {
	if len(fromPort) > 1 {
		return nil, fmt.Errorf("onramp DialContextToPort: expected at most one FROM_PORT, got %d", len(fromPort))
	}

	dialAddr, toPort, err := parseI2PAddrAndVirtualPort(addr)
	if err != nil {
		return nil, fmt.Errorf("onramp DialContextToPort: %v", err)
	}

	selectedFromPort := 0
	if len(fromPort) == 1 {
		selectedFromPort = fromPort[0]
		if err := validateSAMVirtualPort(selectedFromPort); err != nil {
			return nil, fmt.Errorf("onramp DialContextToPort: invalid FROM_PORT: %w", err)
		}
	} else if toPort != 0 {
		selectedFromPort, err = g.getOrCreatePersistentFromPort()
		if err != nil {
			return nil, fmt.Errorf("onramp DialContextToPort: failed to select persistent FROM_PORT: %v", err)
		}
	}

	log.WithFields(logger.Fields{
		"network":   network,
		"address":   dialAddr,
		"from_port": selectedFromPort,
		"to_port":   toPort,
	}).Debug("Attempting to dial with context and explicit SAM virtual ports")

	if _, err = g.samSession(); err != nil {
		log.WithError(err).Error("Failed to create SAM session")
		return nil, fmt.Errorf("onramp DialContextToPort: %v", err)
	}

	streamSub, err := g.setupStreamSubSessionWithPorts(selectedFromPort, toPort)
	if err != nil {
		log.WithError(err).Error("Failed to setup port-specific stream subsession")
		return nil, fmt.Errorf("onramp DialContextToPort: %v", err)
	}

	conn, err := streamSub.StreamSession.DialContext(ctx, dialAddr)
	if err != nil {
		log.WithError(err).Error("Failed to establish port-specific stream connection")
		return nil, err
	}

	log.Debug("Successfully established port-specific stream connection")
	return conn, nil
}

// Close closes the Garlic structure's sessions and listeners.
// When using PRIMARY sessions, closing the PRIMARY session automatically
// closes all subsessions. Legacy session cleanup is maintained for backward
// compatibility.
//
// Close also unregisters this instance from the automatic cleanup registry
// if it was registered via EnableAutoCleanup.
func (g *Garlic) Close() error {
	log.WithField("name", g.getName()).Debug("Closing Garlic sessions")

	// Unregister from automatic cleanup registry and clear finalizer
	registry.unregister(g)

	// A dial that waits would create a new session once the current one is
	// closed, and hold streamSubsMu until that has tunnels.
	g.connMu.Lock()
	g.closing++
	g.closeCount++
	session, sam := g.primary, g.SAM
	g.primary, g.closedSAM = nil, sam
	g.connMu.Unlock()
	defer func() {
		g.connMu.Lock()
		g.closing--
		g.connMu.Unlock()
	}()

	var errors []error

	// Close hybrid2 session (closes its subsessions)
	if g.hybrid2Sub != nil {
		if err := g.hybrid2Sub.Close(); err != nil {
			log.WithError(err).Error("Failed to close hybrid2 session")
			errors = append(errors, fmt.Errorf("hybrid2 session: %v", err))
		} else {
			log.Debug("Hybrid2 session closed successfully")
		}
	}

	// Close hybrid1 session (closes its subsessions)
	if g.hybrid1Sub != nil {
		if err := g.hybrid1Sub.Close(); err != nil {
			log.WithError(err).Error("Failed to close hybrid1 session")
			errors = append(errors, fmt.Errorf("hybrid1 session: %v", err))
		} else {
			log.Debug("Hybrid1 session closed successfully")
		}
	}

	// Close PRIMARY session (automatically closes all subsessions)
	if session != nil {
		if err := session.Close(); err != nil {
			log.WithError(err).Error("Failed to close PRIMARY session")
			errors = append(errors, fmt.Errorf("PRIMARY session: %v", err))
		} else {
			log.Debug("PRIMARY session closed successfully")
		}
	}

	// Close SAM connection
	if sam != nil {
		if err := sam.Close(); err != nil {
			log.WithError(err).Error("Failed to close SAM connection")
			errors = append(errors, fmt.Errorf("SAM connection: %v", err))
		} else {
			log.Debug("SAM connection closed successfully")
		}
	}

	// Clear references
	g.streamSubsMu.Lock()
	g.streamSub = nil
	g.streamSubsByPort = nil
	g.persistentFromPort = 0
	g.streamSubsMu.Unlock()
	g.hybrid2Sub = nil
	g.hybrid1Sub = nil

	if g.Bridge != nil {
		g.Bridge.Stop(context.Background())
	}

	if len(errors) > 0 {
		return fmt.Errorf("onramp Close: %v", errors)
	}

	log.Debug("All sessions closed successfully")
	return nil
}

// Keys returns the I2PKeys for the Garlic structure. If none
// exist, they are created and stored.
func (g *Garlic) Keys() (*i2pkeys.I2PKeys, error) {
	log.WithFields(logger.Fields{
		"name":    g.getName(),
		"address": g.getAddr(),
	}).Debug("Retrieving I2P keys")

	keys, err := i2pKeys(g.getName(), g.getAddr(), g.samUser, g.samPassword)
	if err != nil {
		log.WithError(err).Error("Failed to get I2P keys")
		return &i2pkeys.I2PKeys{}, fmt.Errorf("onramp Keys: %v", err)
	}
	log.Debug("Successfully retrieved I2P keys")
	return &keys, nil
}

func (g *Garlic) DeleteKeys() error {
	log.WithField("name", g.getName()).Debug("Attempting to delete Garlic keys")
	err := DeleteGarlicKeys(g.getName())
	if err != nil {
		log.WithError(err).Error("Failed to delete Garlic keys")
		return err
	}
	// Clear the in-memory keys so subsequent operations will generate new keys
	// rather than continuing to use the deleted keys.
	g.ServiceKeys = nil
	log.Debug("Successfully deleted Garlic keys")
	return nil
}

// Primary returns the underlying PRIMARY session for this Garlic instance.
// If the PRIMARY session has not been created yet, it will be initialized.
// This is useful for integrating with packages like hybrid2 that need
// direct access to the PRIMARY session.
//
// Note: PRIMARY session creation takes 2-5 minutes for I2P tunnel establishment.
func (g *Garlic) Primary() (*primary.PrimarySession, error) {
	// Ensure SAM connection exists
	var err error
	if _, err = g.samSession(); err != nil {
		return nil, fmt.Errorf("onramp Primary: %v", err)
	}
	// Return the primary session (creating it if necessary)
	return g.setupPrimarySession()
}

func newGarlic(tunName, samAddr, user, password string, options []string) (*Garlic, error) {
	log.WithFields(logger.Fields{
		"tunnel_name": tunName,
		"sam_address": samAddr,
		"options":     options,
		"sam_user":    user != "",
	}).Debug("Creating new Garlic instance")

	g := new(Garlic)
	g.name = tunName
	g.addr = samAddr
	g.opts = options
	g.samUser = user
	g.samPassword = password
	g.addr = samAddr
	var err error
	g.Bridge, err = g.newEmbeddedSAMBridge()
	if err != nil {
		log.WithError(err).Error("Failed to create embedded SAM bridge")
		return nil, fmt.Errorf("onramp NewGarlic: %v", err)
	}
	if g.Bridge != nil {
		g.Bridge.Start(context.Background())
		// Bridge.Start is non-blocking: the TCP accept loop runs in a goroutine.
		// Wait until the SAM port is actually accepting connections before we
		// attempt to create a SAM session, otherwise we race and get
		// "connection refused".
		if err := waitForSAMReady(g.getAddr(), 300*time.Second); err != nil {
			log.WithError(err).Error("Embedded SAM bridge did not become ready")
			g.Bridge.Stop(context.Background())
			return nil, fmt.Errorf("onramp NewGarlic: %v", err)
		}
	}
	if _, err = g.samSession(); err != nil {
		log.WithError(err).Error("Failed to create SAM session")
		if g.Bridge != nil {
			g.Bridge.Stop(context.Background())
		}
		return nil, fmt.Errorf("onramp NewGarlic: %v", err)
	}
	// PRIMARY sessions are created lazily on first use (e.g., ListenStream, Dial, ListenPacket)
	// to maintain fast initialization. Session setup takes 2-5 minutes for I2P tunnel establishment.

	// Enable automatic cleanup to guarantee SAM session cleanup even if Close() is not called
	EnableAutoCleanup(g)

	log.Debug("Successfully created new Garlic instance")
	return g, nil
}

// NewGarlic returns a new Garlic struct. It is immediately ready to use with
// I2P streaming using SAMv3.3 PRIMARY sessions.
//
// Design Decision: PRIMARY sessions are created lazily on first use of
// ListenStream(), Dial(), or ListenPacket() rather than eagerly in the constructor.
// This ensures:
// - Fast initialization (2-5 minutes saved on startup)
// - PRIMARY sessions are only created when actually needed
// - Applications can set up multiple Garlic instances without waiting
//
// PRIMARY session creation takes 2-5 minutes for I2P tunnel establishment.
// Subsequent subsession creation is nearly instant once PRIMARY tunnels exist.
//
// Automatic cleanup is enabled by default to ensure SAM sessions are properly
// closed even if Close() is not called (e.g., on program crash or signal termination).
// The cleanup is triggered by SIGINT, SIGTERM, SIGHUP signals and runtime finalizers.
func NewGarlic(tunName, samAddr string, options []string) (*Garlic, error) {
	return newGarlic(tunName, samAddr, "", "", options)
}

// NewGarlicWithAuth returns a new Garlic struct configured to authenticate to
// a SAM bridge using SAM v3.2+ USER/PASSWORD HELLO parameters.
func NewGarlicWithAuth(tunName, samAddr, user, password string, options []string) (*Garlic, error) {
	return newGarlic(tunName, samAddr, user, password, options)
}

// DeleteGarlicKeys deletes the key file at the given path as determined by
// keystore + tunName.
// This is permanent and irreversible, and will change the onion service
// address.
func DeleteGarlicKeys(tunName string) error {
	return deleteKeyFile(tunName, "Garlic", ".i2p.private", I2PKeystorePath, "onramp DeleteGarlicKeys")
}

// I2PKeys returns the I2PKeys at the keystore directory for the given
// tunnel name. If none exist, they are created and stored.
func I2PKeys(tunName, samAddr string) (i2pkeys.I2PKeys, error) {
	return i2pKeys(tunName, samAddr, "", "")
}

func i2pKeys(tunName, samAddr, user, password string) (i2pkeys.I2PKeys, error) {
	log.WithFields(logger.Fields{
		"tunnel_name": tunName,
		"sam_address": samAddr,
	}).Debug("Looking up I2P keys")

	keystore, err := I2PKeystorePath()
	if err != nil {
		log.WithError(err).Error("Failed to get keystore path")
		return i2pkeys.I2PKeys{}, fmt.Errorf("onramp I2PKeys: discovery error %v", err)
	}
	keyspath := filepath.Join(keystore, tunName+".i2p.private")
	log.WithField("path", keyspath).Debug("Checking for existing keys")
	info, err := os.Stat(keyspath)

	// Determine if we need to generate new keys:
	// - File doesn't exist (err != nil)
	// - File exists but is empty (size == 0)
	needNewKeys := err != nil
	if info != nil && info.Size() == 0 {
		log.WithField("path", keyspath).Debug("Keystore empty, will regenerate keys")
		log.Println("onramp I2PKeys: keystore empty, re-generating keys")
		needNewKeys = true
	} else if info != nil {
		log.WithField("path", keyspath).Debug("Found existing keystore")
	}

	if needNewKeys {
		log.WithField("path", keyspath).Debug("Keys not found or empty, generating new keys")
		sam, err := createSAMSession(samAddr, user, password)
		if err != nil {
			log.WithError(err).Error("Failed to create SAM connection")
			return i2pkeys.I2PKeys{}, fmt.Errorf("onramp I2PKeys: SAM error %v", err)
		}
		defer sam.Close()
		log.Debug("SAM connection established")
		keys, err := sam.NewKeys(tunName)
		if err != nil {
			log.WithError(err).Error("Failed to generate new keys")
			return i2pkeys.I2PKeys{}, fmt.Errorf("onramp I2PKeys: keygen error %v", err)
		}
		log.Debug("New keys generated successfully")
		if err = i2pkeys.StoreKeys(keys, keyspath); err != nil {
			log.WithError(err).WithField("path", keyspath).Error("Failed to store generated keys")
			return i2pkeys.I2PKeys{}, fmt.Errorf("onramp I2PKeys: store error %v", err)
		}
		log.WithField("path", keyspath).Debug("Successfully stored new keys")
		return keys, nil
	}

	// Load existing keys
	log.WithField("path", keyspath).Debug("Loading existing keys")
	keys, err := i2pkeys.LoadKeys(keyspath)
	if err != nil {
		log.WithError(err).WithField("path", keyspath).Error("Failed to load existing keys")
		return i2pkeys.I2PKeys{}, fmt.Errorf("onramp I2PKeys: load error %v", err)
	}
	log.Debug("Successfully loaded existing keys")
	return keys, nil
}

// garlics stores managed Garlic instances for package-level functions.
// Initialized to prevent nil map panic when using ListenGarlic/DialGarlic.
var (
	garlics   = make(map[string]*Garlic)
	garlicsMu sync.RWMutex // Protects concurrent access to garlics map
)

// CloseAllGarlic closes all garlics managed by the onramp package. It does not
// affect objects instantiated by an app directly (use EnableAutoCleanup for those).
// This function also runs any registered cleanup hooks.
func CloseAllGarlic() {
	// Close the shared default dialer first
	defaultDialerMu.Lock()
	if defaultDialer != nil {
		log.Debug("Closing shared default dialer")
		if err := defaultDialer.Close(); err != nil {
			log.WithError(err).Error("Error closing default dialer")
		}
		defaultDialer = nil
	}
	defaultDialerMu.Unlock()

	// Run cleanup hooks first
	runCleanupHooks()

	garlicsMu.Lock()
	defer garlicsMu.Unlock()
	log.WithField("count", len(garlics)).Debug("Closing all Garlic connections")
	for i, g := range garlics {
		log.WithFields(logger.Fields{
			"index": i,
			"name":  g.name,
		}).Debug("Closing Garlic connection")

		log.Println("Closing garlic", g.name)
		// Close directly instead of calling CloseGarlic to avoid recursive lock
		if err := g.Close(); err != nil {
			log.WithError(err).Error("Error closing Garlic connection")
		}
		delete(garlics, i)
	}
	log.Debug("All Garlic connections closed")
}

// CloseGarlic closes the Garlic at the given index. It does not affect Garlic
// objects instantiated by an app.
func CloseGarlic(tunName string) {
	garlicsMu.Lock()
	defer garlicsMu.Unlock()
	log.WithField("tunnel_name", tunName).Debug("Attempting to close Garlic connection")
	g, ok := garlics[tunName]
	if ok {
		log.Debug("Found Garlic connection, closing")
		err := g.Close()
		if err != nil {
			log.WithError(err).Error("Error closing Garlic connection")
		} else {
			log.Debug("Successfully closed Garlic connection")
		}
		delete(garlics, tunName) // Remove from map after closing
	} else {
		log.Debug("No Garlic connection found for tunnel name")
	}
}

// SAM_ADDR is the default I2P SAM address. It can be overridden by the
// struct or by changing this variable.
var SAM_ADDR = "127.0.0.1:7656"

// ListenGarlic returns a net.Listener for a garlic structure's keys
// corresponding to a structure managed by the onramp library
// and not instantiated by an app.
func ListenGarlic(network, keys string) (net.Listener, error) {
	log.WithFields(logger.Fields{
		"network":  network,
		"keys":     keys,
		"sam_addr": SAM_ADDR,
	}).Debug("Creating new Garlic listener")

	// Check if we already have a Garlic instance for this key
	garlicsMu.RLock()
	existing, exists := garlics[keys]
	garlicsMu.RUnlock()

	if exists {
		log.WithField("keys", keys).Debug("Reusing existing Garlic instance")
		return existing.Listen()
	}

	return createAndRegisterListener(
		func() (*Garlic, error) {
			return NewGarlic(keys, SAM_ADDR, OPT_DEFAULTS)
		},
		func(instance *Garlic) {
			garlicsMu.Lock()
			garlics[keys] = instance
			garlicsMu.Unlock()
		},
		func(instance *Garlic) (net.Listener, error) {
			return instance.Listen()
		},
		"Failed to create new Garlic",
		"onramp Listen: %v",
		"Failed to create Garlic listener",
		"Garlic service registered, creating listener",
		"Successfully created Garlic listener",
	)
}

// defaultDialer is the shared Garlic instance used for package-level DialGarlic calls.
// It is lazily initialized on first use and provides a consistent I2P identity
// for all outbound connections made via DialGarlic().
var (
	defaultDialer   *Garlic
	defaultDialerMu sync.Mutex
)

// DialGarlic returns a net.Conn for a garlic structure's keys
// corresponding to a structure managed by the onramp library
// and not instantiated by an app.
//
// All outbound connections share a single Garlic instance (and I2P identity)
// to minimize resource usage and provide consistent client identity.
func DialGarlic(network, addr string) (net.Conn, error) {
	log.WithFields(logger.Fields{
		"network":  network,
		"address":  addr,
		"sam_addr": SAM_ADDR,
	}).Debug("Creating new Garlic connection")

	// Use a shared dialer instance for all outbound connections
	// This ensures consistent client identity and reduces resource usage
	defaultDialerMu.Lock()
	if defaultDialer == nil {
		var err error
		defaultDialer, err = NewGarlic("onramp-dialer", SAM_ADDR, OPT_DEFAULTS)
		if err != nil {
			defaultDialerMu.Unlock()
			log.WithError(err).Error("Failed to create shared dialer Garlic")
			return nil, fmt.Errorf("onramp Dial: %v", err)
		}
		log.Debug("Created new shared dialer Garlic instance")
	}
	g := defaultDialer
	defaultDialerMu.Unlock()

	log.WithField("address", addr).Debug("Attempting to dial")
	conn, err := g.Dial(network, addr)
	if err != nil {
		log.WithError(err).Error("Failed to dial connection")
		return nil, err
	}

	log.Debug("Successfully established Garlic connection")
	return conn, nil
}
