package mysql

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net"
	"testing"
	"time"
)

// tags: client_protocol
func TestGreetingPayload(t *testing.T) {
	config := DefaultHandshakeConfig(42)
	handshake, err := NewHandshake(config)
	if err != nil {
		t.Fatal(err)
	}
	payload := handshake.GreetingPayload()
	if payload[0] != ProtocolVersion10 {
		t.Fatalf("protocol = %d", payload[0])
	}
	if !bytes.Contains(payload, []byte(config.ServerVersion+"\x00")) {
		t.Fatal("server version missing")
	}
	if binary.LittleEndian.Uint32(payload[len(config.ServerVersion)+2:]) != 42 {
		t.Fatal("connection ID missing")
	}
	if bytes.Count(handshake.Seed(), []byte{0}) != 0 {
		t.Fatal("seed contains null byte")
	}
}

// tags: client_protocol
func TestHandshakeGreetingAndResponseExchange(t *testing.T) {
	serverConnection, clientConnection := net.Pipe()
	defer serverConnection.Close()
	defer clientConnection.Close()
	codec, _ := NewCodec(1 << 20)
	serverClient := &Client{
		connection:  serverConnection,
		codec:       codec,
		idleTimeout: time.Second,
	}
	handshake, _ := NewHandshake(DefaultHandshakeConfig(9))

	serverResult := make(chan error, 1)
	go func() {
		if err := handshake.SendGreeting(serverClient); err != nil {
			serverResult <- err
			return
		}
		response, err := handshake.ReadResponse(serverClient)
		if err == nil && response.Username != "driver-user" {
			err = errors.New("wrong handshake username")
		}
		serverResult <- err
	}()

	greeting, err := codec.ReadMessage(clientConnection)
	if err != nil {
		t.Fatal(err)
	}
	if greeting.Sequence != 0 || greeting.Payload[0] != ProtocolVersion10 {
		t.Fatalf("greeting = %+v", greeting)
	}
	response := buildHandshakeResponse(DefaultServerCapabilities, 45, "driver-user", []byte{1}, "", DefaultAuthPlugin, nil)
	if _, err := codec.WriteMessage(clientConnection, greeting.NextSequence, response); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-serverResult:
		if err != nil {
			t.Fatal(err)
		}
	case <-context.Background().Done():
		t.Fatal("unreachable context completed")
	case <-time.After(time.Second):
		t.Fatal("handshake exchange timed out")
	}
}

// tags: client_protocol
func TestParseHandshakeResponse(t *testing.T) {
	config := DefaultHandshakeConfig(1)
	handshake, _ := NewHandshake(config)
	capabilities := DefaultServerCapabilities | ClientFoundRows
	payload := buildHandshakeResponse(capabilities, 45, "app_user", []byte{1, 2, 3}, "app", DefaultAuthPlugin, map[string]string{
		"_client_name": "go-sql-driver",
		"secret":       "must-not-log",
	})
	response, err := handshake.ParseResponse(payload)
	if err != nil {
		t.Fatal(err)
	}
	if response.Username != "app_user" || response.Database != "app" || response.AuthPlugin != DefaultAuthPlugin {
		t.Fatalf("response = %+v", response)
	}
	if !bytes.Equal(response.AuthResponse, []byte{1, 2, 3}) {
		t.Fatalf("auth response = %v", response.AuthResponse)
	}
	safe := SafeConnectionAttributes(response.Attributes)
	if safe["_client_name"] != "go-sql-driver" {
		t.Fatalf("safe attributes = %v", safe)
	}
	if _, ok := safe["secret"]; ok {
		t.Fatal("unapproved attribute was retained")
	}
}

// tags: client_protocol, tls
func TestParseTLSRequest(t *testing.T) {
	config := DefaultHandshakeConfig(1)
	config.Capabilities |= ClientSSL
	handshake, _ := NewHandshake(config)
	payload := make([]byte, 32)
	binary.LittleEndian.PutUint32(payload, uint32(DefaultServerCapabilities|ClientSSL))
	payload[8] = 45
	response, err := handshake.ParseResponse(payload)
	if err != nil {
		t.Fatal(err)
	}
	if !response.WantsTLS {
		t.Fatal("TLS request was not recognized")
	}
}

// tags: client_protocol
func TestParseRejectsUnsupportedCompression(t *testing.T) {
	handshake, _ := NewHandshake(DefaultHandshakeConfig(1))
	payload := buildHandshakeResponse(DefaultServerCapabilities|ClientCompress, 45, "user", nil, "", DefaultAuthPlugin, nil)
	_, err := handshake.ParseResponse(payload)
	if !errors.Is(err, ErrUnsupportedCapability) {
		t.Fatalf("error = %v", err)
	}
}

// tags: client_protocol
func TestParseDoesNotNegotiateClientOnlyMultiStatements(t *testing.T) {
	config := DefaultHandshakeConfig(7)
	config.Capabilities &^= ClientMultiStatements
	handshake, err := NewHandshake(config)
	if err != nil {
		t.Fatal(err)
	}
	payload := buildHandshakeResponse(config.Capabilities|ClientMultiStatements, 45, "user", nil, "", DefaultAuthPlugin, nil)
	response, err := handshake.ParseResponse(payload)
	if err != nil {
		t.Fatal(err)
	}
	if response.Negotiated&ClientMultiStatements != 0 {
		t.Fatal("client-only multi-statements capability was negotiated")
	}
}

// Node mysql2 and others send flags such as IGNORE_SPACE, ODBC or
// SSL_VERIFY_SERVER_CERT without checking whether the server offered them.
// tags: client_protocol, auth
func TestParseIgnoresFlagsTheServerDidNotOffer(t *testing.T) {
	handshake, _ := NewHandshake(DefaultHandshakeConfig(1))
	extra := Capability(1<<30) | ClientIgnoreSpace | Capability(1<<6)
	payload := buildHandshakeResponse(DefaultServerCapabilities|extra, 45, "user", nil, "", DefaultAuthPlugin, nil)
	response, err := handshake.ParseResponse(payload)
	if err != nil {
		t.Fatal(err)
	}
	if response.Negotiated&extra != 0 || response.ClientCapabilities&ClientIgnoreSpace == 0 {
		t.Fatalf("negotiated=%x client=%x", response.Negotiated, response.ClientCapabilities)
	}
}

// tags: client_protocol, auth
func TestParseKeepsClientCharsetAndRejectsMalformedPayload(t *testing.T) {
	handshake, _ := NewHandshake(DefaultHandshakeConfig(1))
	payload := buildHandshakeResponse(DefaultServerCapabilities, 8, "user", nil, "", DefaultAuthPlugin, nil)
	if response, err := handshake.ParseResponse(payload); err != nil || response.CharsetID != 8 {
		t.Fatalf("charset = %d err=%v", response.CharsetID, err)
	}
	if _, err := handshake.ParseResponse([]byte{1, 2, 3}); !errors.Is(err, ErrMalformedHandshake) {
		t.Fatalf("malformed error = %v", err)
	}
}

// tags: client_protocol
func TestParseRejectsOversizedAttributes(t *testing.T) {
	config := DefaultHandshakeConfig(1)
	config.MaxAttributesBytes = 4
	handshake, _ := NewHandshake(config)
	payload := buildHandshakeResponse(DefaultServerCapabilities, 45, "user", nil, "", DefaultAuthPlugin, map[string]string{"key": "value"})
	if _, err := handshake.ParseResponse(payload); !errors.Is(err, ErrMalformedHandshake) {
		t.Fatalf("error = %v", err)
	}
}

// tags: client_protocol
func FuzzParseHandshakeResponse(f *testing.F) {
	handshake, _ := NewHandshake(DefaultHandshakeConfig(1))
	f.Add([]byte{1, 2, 3})
	f.Add(buildHandshakeResponse(DefaultServerCapabilities, 45, "user", []byte{1}, "", DefaultAuthPlugin, nil))
	f.Fuzz(func(t *testing.T, payload []byte) {
		_, _ = handshake.ParseResponse(payload)
	})
}

// tags: client_protocol
func buildHandshakeResponse(capabilities Capability, charset byte, username string, auth []byte, database, plugin string, attributes map[string]string) []byte {
	payload := make([]byte, 32)
	binary.LittleEndian.PutUint32(payload, uint32(capabilities))
	binary.LittleEndian.PutUint32(payload[4:], 1<<20)
	payload[8] = charset
	payload = appendNullTerminated(payload, username)
	payload = appendLenEncoded(payload, auth)
	if capabilities&ClientConnectWithDB != 0 {
		payload = appendNullTerminated(payload, database)
	}
	if capabilities&ClientPluginAuth != 0 {
		payload = appendNullTerminated(payload, plugin)
	}
	if capabilities&ClientConnectAttrs != 0 {
		var encoded []byte
		for key, value := range attributes {
			encoded = appendLenEncoded(encoded, []byte(key))
			encoded = appendLenEncoded(encoded, []byte(value))
		}
		payload = appendLenEncoded(payload, encoded)
	}
	return payload
}

// tags: client_protocol
func appendLenEncoded(target, value []byte) []byte {
	if len(value) >= 0xfb {
		panic("test helper only supports short values")
	}
	target = append(target, byte(len(value)))
	return append(target, value...)
}
