package wire

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"sync"
	"testing"
	"time"

	protocol "github.com/podopodo/db_accelerator/internal/protocol/mysql"
)

const (
	testPassword      = "s3cret-canary"
	offeredByServer   = 0xffffffff &^ protocol.ClientSSL
	testChallenge     = "abcdefghijklmnopqrst"
	testNonce         = "0123456789abcdef0123456789abcdef"
	testServerVersion = "5.5.5-10.11.6-MariaDB-log"
)

var testCertificate = sync.OnceValue(func() tls.Certificate {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "wire test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		panic(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		panic(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}
})

var testRSAKey = sync.OnceValue(func() *rsa.PrivateKey {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return key
})

// tags: upstream_wire
func publicKeyPEM(t testing.TB, key any) []byte {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
}

// tags: upstream_wire
func serverTLS(t testing.TB, version uint16) *tls.Config {
	t.Helper()
	return &tls.Config{Certificates: []tls.Certificate{testCertificate()}, MinVersion: version, MaxVersion: version}
}

// tags: upstream_wire
func trustingTLS() *tls.Config {
	roots := x509.NewCertPool()
	roots.AddCert(testCertificate().Leaf)
	return &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
}

// tags: upstream_wire
func greetingPayload(version, plugin, challenge string, capabilities protocol.Capability) []byte {
	payload := append([]byte{10}, version...)
	payload = append(payload, 0, 0x39, 0x30, 0, 0) // thread id 12345
	payload = append(append(payload, challenge[:8]...), 0)
	payload = binary.LittleEndian.AppendUint16(payload, uint16(capabilities))
	payload = append(payload, 45)
	payload = binary.LittleEndian.AppendUint16(payload, 2)
	payload = binary.LittleEndian.AppendUint16(payload, uint16(capabilities>>16))
	payload = append(payload, byte(len(challenge)+1))
	payload = append(payload, make([]byte, 10)...)
	payload = append(append(payload, challenge[8:]...), 0)
	return append(append(payload, plugin...), 0)
}

// loginRequest is a decoded login packet.
type loginRequest struct {
	capabilities protocol.Capability
	collation    byte
	user         string
	response     []byte
	database     string
	plugin       string
	attributes   []byte
}

// tags: upstream_wire
func parseLogin(payload []byte) (loginRequest, error) {
	var login loginRequest
	if len(payload) < 33 {
		return login, fmt.Errorf("login packet of %d bytes", len(payload))
	}
	login.capabilities = protocol.Capability(binary.LittleEndian.Uint32(payload))
	login.collation = payload[8]
	field := func() []byte {
		length, size, ok := lengthEncoded(payload)
		if !ok || int(length) > len(payload)-size {
			payload = nil
			return nil
		}
		value := payload[size : size+int(length)]
		payload = payload[size+int(length):]
		return value
	}
	payload = payload[32:]
	login.user, payload, _ = cutNUL(payload)
	login.response = field() // a length below 251 reads the same with and without LENENC
	if login.capabilities&protocol.ClientConnectWithDB != 0 {
		login.database, payload, _ = cutNUL(payload)
	}
	if login.capabilities&protocol.ClientPluginAuth != 0 {
		login.plugin, payload, _ = cutNUL(payload)
	}
	if login.capabilities&protocol.ClientConnectAttrs != 0 {
		login.attributes = field()
	}
	if len(payload) != 0 {
		return login, fmt.Errorf("%d trailing bytes in login packet", len(payload))
	}
	return login, nil
}

// loginServer is a scripted server for one connection phase.
type loginServer struct {
	version      string
	plugin       string
	challenge    string
	capabilities protocol.Capability
	tls          *tls.Config
	afterGreet   []byte // extra bytes sent right behind the greeting
	script       func(s *loginSession) error
}

// loginSession is the server's view of one connection.
type loginSession struct {
	raw      *recordingConn
	stream   net.Conn
	sequence uint8
	login    loginRequest
}

// recordingConn keeps every byte the client put on the network.
type recordingConn struct {
	net.Conn
	received bytes.Buffer
}

// tags: upstream_wire
func (r *recordingConn) Read(target []byte) (int, error) {
	count, err := r.Conn.Read(target)
	r.received.Write(target[:count])
	return count, err
}

// tags: upstream_wire
func (s *loginSession) send(payload []byte) error {
	response := newFrames(s.sequence).add(payload)
	s.sequence = response.sequence
	_, err := s.stream.Write(response.data)
	return err
}

// tags: upstream_wire
func (s *loginSession) receive() ([]byte, error) {
	codec, err := protocol.NewCodec(1 << 20)
	if err != nil {
		return nil, err
	}
	message, err := codec.ReadMessage(s.stream)
	if err != nil {
		return nil, err
	}
	if message.Sequence != s.sequence {
		return nil, fmt.Errorf("client sequence %d, want %d", message.Sequence, s.sequence)
	}
	s.sequence = message.NextSequence
	return message.Payload, nil
}

// tags: upstream_wire
func (s *loginSession) switchTo(plugin, challenge string) ([]byte, error) {
	request := append(append([]byte{0xfe}, plugin...), 0)
	if err := s.send(append(request, challenge...)); err != nil {
		return nil, err
	}
	return s.receive()
}

// tags: upstream_wire
func (s *loginSession) accept() error { return s.send(okPayload(0, 0, 2, 0)) }

// tags: upstream_wire
// start serves one connection and returns its address. result yields the
// server's error and the bytes it received.
func (l loginServer) start(t *testing.T) (address string, result func() (error, []byte)) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	if l.version == "" {
		l.version = testServerVersion
	}
	if l.plugin == "" {
		l.plugin = pluginNative
	}
	if l.challenge == "" {
		l.challenge = testChallenge
	}
	if l.capabilities == 0 {
		l.capabilities = offeredByServer
	}
	if l.tls != nil {
		l.capabilities |= protocol.ClientSSL
	}
	type outcome struct {
		err      error
		received []byte
	}
	finished := make(chan outcome, 1)
	go func() {
		socket, err := listener.Accept()
		if err != nil {
			finished <- outcome{err: err}
			return
		}
		defer socket.Close()
		_ = socket.SetDeadline(time.Now().Add(10 * time.Second))
		raw := &recordingConn{Conn: socket}
		session := &loginSession{raw: raw, stream: raw}
		err = l.serve(session)
		finished <- outcome{err: err, received: raw.received.Bytes()}
	}()
	return listener.Addr().String(), func() (error, []byte) {
		done := <-finished
		return done.err, done.received
	}
}

// tags: upstream_wire
func (l loginServer) serve(s *loginSession) error {
	greeting := newFrames(0).add(greetingPayload(l.version, l.plugin, l.challenge, l.capabilities))
	s.sequence = 1
	if _, err := s.stream.Write(append(greeting.data, l.afterGreet...)); err != nil {
		return err
	}
	if l.tls != nil {
		request, err := s.receive()
		if err != nil {
			return err
		}
		if len(request) != 32 || protocol.Capability(binary.LittleEndian.Uint32(request))&protocol.ClientSSL == 0 {
			return errors.New("client did not ask for TLS")
		}
		session := tls.Server(s.raw, l.tls)
		if err := session.Handshake(); err != nil {
			return err
		}
		s.stream = session
	}
	payload, err := s.receive()
	if err != nil {
		return err
	}
	if s.login, err = parseLogin(payload); err != nil {
		return err
	}
	return l.script(s)
}
