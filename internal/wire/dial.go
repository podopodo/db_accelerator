package wire

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/podopodo/db_accelerator/internal/pollconn"

	protocol "github.com/podopodo/db_accelerator/internal/protocol/mysql"
)

const (
	mariadbVersionPrefix = "5.5.5-"
	clientName           = "db-accelerator"
	clientMaxPacket      = 1 << 30

	// redialAfter is how long a TCP connection attempt may stay without any
	// answer before another one is made beside it.
	redialAfter = 500 * time.Millisecond
)

// The capabilities decide the packet format, so they are fixed: response
// packets must match what the gateway negotiates with its own clients.
const (
	requiredCapabilities = protocol.ClientProtocol41 | protocol.ClientSecureConnection

	baseCapabilities = requiredCapabilities |
		protocol.ClientLongPassword |
		protocol.ClientLongFlag |
		protocol.ClientTransactions |
		protocol.ClientMultiResults |
		protocol.ClientPSMultiResults

	// These only change the login packet and are used when offered.
	loginCapabilities = protocol.ClientPluginAuth |
		protocol.ClientPluginAuthLenencClientData |
		protocol.ClientConnectAttrs
)

// tags: upstream_wire
// Dial connects, upgrades to TLS as configured and authenticates. A server
// that rejects the connection yields *ServerError, a network failure
// net.Error, and an ended context its own error.
func Dial(ctx context.Context, config Config) (*Conn, error) {
	if strings.ContainsRune(config.User, 0) || strings.ContainsRune(config.Database, 0) {
		return nil, errors.New("wire: user and database must not contain a NUL byte")
	}
	if config.DialTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, config.DialTimeout)
		defer cancel()
	}
	raw, err := dialTCP(ctx, redialAfter, func(ctx context.Context) (net.Conn, error) {
		// A resolver lets lookups of the same name that run at once share one
		// answer. With its own, an attempt does not wait for an older lookup.
		dialer := net.Dialer{Resolver: new(net.Resolver)}
		return dialer.DialContext(ctx, "tcp", config.Address)
	})
	if err != nil {
		return nil, fmt.Errorf("wire: dial %s: %w", config.Address, err)
	}
	c := newConn(pollconn.Wrap(raw))
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	err = c.handshake(ctx, config)
	if !stop() {
		var rejection *ServerError
		if !errors.As(err, &rejection) {
			err = fmt.Errorf("wire: connect: %w", ctx.Err())
		}
	}
	if err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

// dialTCP returns the result of the first attempt that has one. An attempt made
// while a server restarts or moves can stay without an answer for seconds, when
// its address belongs to nobody or its name is unknown for a moment: Docker's
// name server then takes 4 seconds. A new attempt gets through as soon as the
// server is back. Two at most run at once: the first, for slow networks, and the
// latest.
// tags: upstream_wire, failure_recovery
func dialTCP(ctx context.Context, again time.Duration, dial func(context.Context) (net.Conn, error)) (net.Conn, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		conn     net.Conn
		err      error
		replaced func() error
	}
	results := make(chan result)
	attempt := func(own context.Context) {
		conn, err := dial(own)
		select {
		case results <- result{conn, err, own.Err}:
		case <-ctx.Done():
			if conn != nil {
				_ = conn.Close()
			}
		}
	}
	go attempt(ctx)
	ticker := time.NewTicker(again)
	defer ticker.Stop()
	replace := func() {}
	for {
		select {
		case received := <-results:
			switch {
			case received.err == nil:
				return received.conn, nil
			case ctx.Err() != nil: // reported below
			case received.replaced() == nil:
				return nil, received.err
			}
		case <-ticker.C:
			replace()
			latest, stop := context.WithCancel(ctx)
			replace = stop
			go attempt(latest)
		case <-ctx.Done():
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: ctx.Err()}
		}
	}
}

// tags: upstream_wire
// handshake runs the connection phase from the greeting to the final OK.
func (c *Conn) handshake(ctx context.Context, config Config) error {
	payload, err := c.readLoginPacket()
	if err != nil {
		return err
	}
	greeting, err := parseGreeting(payload)
	if err != nil {
		return c.fail(err)
	}
	c.version = greeting.version
	c.threadID = greeting.threadID
	c.status = greeting.status

	capabilities := baseCapabilities | greeting.capabilities&loginCapabilities
	if config.FoundRows {
		capabilities |= protocol.ClientFoundRows
		c.foundRows = true
	}
	if config.Database != "" {
		capabilities |= protocol.ClientConnectWithDB
	}
	secure := false
	if config.TLS != nil {
		switch {
		case greeting.capabilities&protocol.ClientSSL != 0:
			capabilities |= protocol.ClientSSL
			if err := c.startTLS(ctx, config, capabilities); err != nil {
				return c.fail(err)
			}
			secure = true
		case !config.AllowPlaintextFallback:
			return c.fail(ErrNoTLS)
		}
	}

	login := authenticator{password: config.Password, secure: secure, plugin: greeting.plugin, challenge: greeting.challenge}
	response, err := login.initial()
	if err != nil {
		return c.fail(err)
	}
	if err := c.writeMessage(loginPayload(config, capabilities, login.plugin, response), 0); err != nil {
		return err
	}
	return c.authenticate(&login)
}

// tags: upstream_wire
// startTLS asks for encryption and upgrades the stream. Nothing secret has
// been sent at this point.
func (c *Conn) startTLS(ctx context.Context, config Config, capabilities protocol.Capability) error {
	// writeMessage also rejects plaintext a third party may have injected
	// behind the greeting.
	if err := c.writeMessage(loginPrefix(config, capabilities), 0); err != nil {
		return err
	}
	settings := config.TLS
	if settings.ServerName == "" && !settings.InsecureSkipVerify {
		host, _, err := net.SplitHostPort(config.Address)
		if err != nil {
			return fmt.Errorf("wire: tls server name: %w", err)
		}
		settings = settings.Clone()
		settings.ServerName = host
	}
	session := tls.Client(c.raw, settings)
	if err := session.HandshakeContext(ctx); err != nil {
		return fmt.Errorf("wire: tls handshake: %w", err)
	}
	c.stream = session
	return nil
}

// tags: upstream_wire
// readLoginPacket reads one single-frame packet of the connection phase. The
// result is valid until the next read or write.
func (c *Conn) readLoginPacket() ([]byte, error) {
	if err := c.fill(headerBytes, 0); err != nil {
		return nil, err
	}
	header := c.buffer[c.read : c.read+headerBytes]
	length := int(header[0]) | int(header[1])<<8 | int(header[2])<<16
	if header[3] != c.sequence {
		return nil, c.fail(fmt.Errorf("%w: %w: got %d want %d", ErrProtocol, protocol.ErrSequence, header[3], c.sequence))
	}
	if length == 0 || length > len(c.buffer)-headerBytes {
		return nil, c.fail(violation("connection phase packet of %d bytes", length))
	}
	if err := c.fill(headerBytes+length, 0); err != nil {
		return nil, err
	}
	payload := c.buffer[c.read+headerBytes : c.read+headerBytes+length]
	c.read += headerBytes + length
	c.sequence++
	return payload, nil
}

// greeting is the server's initial handshake packet.
type greeting struct {
	version      string
	threadID     uint32
	capabilities protocol.Capability
	status       uint16
	challenge    []byte
	plugin       string
}

// tags: upstream_wire
func parseGreeting(payload []byte) (greeting, error) {
	var result greeting
	if payload[0] == markerERR {
		rejection, err := parseServerError(payload)
		if err != nil {
			return result, err
		}
		return result, fmt.Errorf("wire: connect: %w", rejection)
	}
	if payload[0] != protocol.ProtocolVersion10 {
		return result, violation("unsupported protocol version %d", payload[0])
	}
	version, rest, ok := cutNUL(payload[1:])
	// thread id 4, challenge 8, filler 1, capabilities 2, charset 1, status 2,
	// capabilities 2, challenge length 1, reserved 10
	if !ok || len(rest) < 31 {
		return result, violation("malformed greeting")
	}
	result.version = version
	if trimmed := strings.TrimPrefix(version, mariadbVersionPrefix); trimmed != "" && trimmed[0] >= '0' && trimmed[0] <= '9' {
		result.version = trimmed
	}
	result.threadID = binary.LittleEndian.Uint32(rest)
	result.capabilities = protocol.Capability(uint32(binary.LittleEndian.Uint16(rest[13:])) | uint32(binary.LittleEndian.Uint16(rest[18:]))<<16)
	if result.capabilities&requiredCapabilities != requiredCapabilities {
		return result, violation("server lacks protocol 4.1 authentication")
	}
	result.status = binary.LittleEndian.Uint16(rest[16:])
	result.challenge = append(result.challenge, rest[4:12]...)
	second := max(13, int(rest[20])-8)
	rest = rest[31:]
	if len(rest) < second {
		return result, violation("malformed greeting")
	}
	result.challenge = append(result.challenge, rest[:second]...)
	if result.capabilities&protocol.ClientPluginAuth != 0 {
		// Some old servers leave out the final NUL.
		plugin, _, _ := cutNUL(rest[second:])
		result.plugin = plugin
	}
	return result, nil
}

// tags: upstream_wire
// cutNUL splits data at its first NUL. Without one, all of data is the value.
func cutNUL(data []byte) (value string, rest []byte, found bool) {
	for index, char := range data {
		if char == 0 {
			return string(data[:index]), data[index+1:], true
		}
	}
	return string(data), nil, false
}

// tags: upstream_wire
// loginPrefix is the fixed part of the login packet, and all of an SSLRequest.
func loginPrefix(config Config, capabilities protocol.Capability) []byte {
	payload := make([]byte, 0, 256)
	payload = binary.LittleEndian.AppendUint32(payload, uint32(capabilities))
	payload = binary.LittleEndian.AppendUint32(payload, clientMaxPacket)
	payload = append(payload, config.collation())
	return append(payload, make([]byte, 23)...)
}

// tags: upstream_wire
func loginPayload(config Config, capabilities protocol.Capability, plugin string, response []byte) []byte {
	payload := loginPrefix(config, capabilities)
	payload = append(append(payload, config.User...), 0)
	if capabilities&protocol.ClientPluginAuthLenencClientData != 0 {
		payload = protocol.AppendLengthEncodedBytes(payload, response)
	} else {
		payload = append(append(payload, byte(len(response))), response...)
	}
	if capabilities&protocol.ClientConnectWithDB != 0 {
		payload = append(append(payload, config.Database...), 0)
	}
	if capabilities&protocol.ClientPluginAuth != 0 {
		payload = append(append(payload, plugin...), 0)
	}
	if capabilities&protocol.ClientConnectAttrs != 0 {
		attributes := protocol.AppendLengthEncodedBytes(nil, []byte("_client_name"))
		attributes = protocol.AppendLengthEncodedBytes(attributes, []byte(clientName))
		payload = protocol.AppendLengthEncodedBytes(payload, attributes)
	}
	return payload
}
