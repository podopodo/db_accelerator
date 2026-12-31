package wire

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	protocol "github.com/podopodo/db_accelerator/internal/protocol/mysql"
)

// MariaDB documents this verifier for the password "secret".
const (
	ed25519Password = "secret"
	ed25519Verifier = "ZIgUREUg5PVgQ6LskhXmO+eZLS0nC8be6HPjYWR4YJY"
)

// tags: upstream_wire
func TestDialNegotiation(t *testing.T) {
	const always = protocol.ClientLongPassword | protocol.ClientLongFlag | protocol.ClientProtocol41 | protocol.ClientTransactions |
		protocol.ClientSecureConnection | protocol.ClientPluginAuth | protocol.ClientPluginAuthLenencClientData |
		protocol.ClientMultiResults | protocol.ClientPSMultiResults | protocol.ClientConnectAttrs
	const oldServer = always &^ (protocol.ClientPluginAuth | protocol.ClientPluginAuthLenencClientData | protocol.ClientConnectAttrs)
	tests := []struct {
		name         string
		config       Config
		offered      protocol.Capability
		capabilities protocol.Capability
		collation    byte
	}{
		{name: "plain", capabilities: always, collation: 45},
		{name: "database and found rows", config: Config{Database: "shop", FoundRows: true, CollationID: 255}, capabilities: always | protocol.ClientConnectWithDB | protocol.ClientFoundRows, collation: 255},
		// MariaDB leaves CLIENT_LONG_PASSWORD out of its own flags.
		{name: "server without long password", offered: offeredByServer &^ protocol.ClientLongPassword, capabilities: always, collation: 45},
		{name: "server without plugins or attributes", offered: oldServer, capabilities: oldServer, collation: 45},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var login loginRequest
			address, result := loginServer{capabilities: test.offered, script: func(s *loginSession) error {
				login = s.login
				return s.send(okPayload(0, 0, 0x4002, 0))
			}}.start(t)
			test.config.Address, test.config.User, test.config.Password = address, "app", testPassword
			c, err := Dial(context.Background(), test.config)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			if err, _ := result(); err != nil {
				t.Fatal(err)
			}
			if login.capabilities != test.capabilities || login.collation != test.collation || login.user != "app" || login.database != test.config.Database {
				t.Fatalf("login = %+v, want capabilities %#x", login, test.capabilities)
			}
			if !protocol.NativePasswordMatches(login.response, testPassword, []byte(testChallenge)) {
				t.Fatalf("login = %+v", login)
			}
			if test.capabilities == oldServer {
				return
			}
			if login.plugin != pluginNative {
				t.Fatalf("plugin = %q", login.plugin)
			}
			if string(login.attributes) != "\x0c_client_name\x0edb-accelerator" {
				t.Fatalf("attributes = %q", login.attributes)
			}
			if c.ServerVersion() != "10.11.6-MariaDB-log" || c.ThreadID() != 12345 || c.Status() != 0x4002 || c.FoundRows() != test.config.FoundRows ||
				c.Broken() || time.Since(c.CreatedAt()) > time.Minute {
				t.Fatalf("version=%q thread=%d status=%#x found=%t", c.ServerVersion(), c.ThreadID(), c.Status(), c.FoundRows())
			}
		})
	}
}

// tags: upstream_wire
func TestServerVersionPrefix(t *testing.T) {
	for sent, want := range map[string]string{
		"5.5.5-10.6.18-MariaDB": "10.6.18-MariaDB", "11.7.2-MariaDB": "11.7.2-MariaDB", "8.4.13": "8.4.13", "5.5.5-m3-log": "5.5.5-m3-log", "5.5.5-": "5.5.5-",
	} {
		parsed, err := parseGreeting(greetingPayload(sent, pluginNative, testChallenge, offeredByServer))
		if err != nil || parsed.version != want {
			t.Errorf("version %q became %q (%v), want %q", sent, parsed.version, err, want)
		}
	}
}

// tags: upstream_wire
func matchesCachingSHA2(token []byte, password, challenge string) bool {
	stage1 := sha256.Sum256([]byte(password))
	verifier := sha256.Sum256(stage1[:])
	mask := sha256.Sum256(append(verifier[:], challenge...))
	if len(token) != len(mask) {
		return false
	}
	for index := range mask {
		mask[index] ^= token[index]
	}
	return sha256.Sum256(mask[:]) == verifier
}

// tags: upstream_wire
func opensWithRSA(sealed []byte, password, challenge string) bool {
	masked, err := rsa.DecryptOAEP(sha1.New(), rand.Reader, testRSAKey(), sealed, nil)
	if err != nil {
		return false
	}
	for index := range masked {
		masked[index] ^= challenge[index%len(challenge)]
	}
	return string(masked) == password+"\x00"
}

// tags: upstream_wire
func expect(ok bool, what string) error {
	if !ok {
		return errors.New("server check failed: " + what)
	}
	return nil
}

// tags: upstream_wire
func TestDialAuthenticationPlugins(t *testing.T) {
	const second = "TSRQPONMLKJIHGFEDCBA" // challenge sent with a plugin switch
	key := publicKeyPEM(t, &testRSAKey().PublicKey)
	more := func(data ...byte) []byte { return append([]byte{1}, data...) }
	tests := []struct {
		name     string
		password string
		secure   bool
		plugin   string
		script   func(s *loginSession) error
	}{
		{name: "native after a switch", password: testPassword, plugin: pluginCachingSHA2, script: func(s *loginSession) error {
			reply, err := s.switchTo(pluginNative, second+"\x00")
			return errors.Join(err, expect(protocol.NativePasswordMatches(reply, testPassword, []byte(second)), "token"), s.accept())
		}},
		{name: "native with an empty password", script: func(s *loginSession) error {
			return errors.Join(expect(len(s.login.response) == 0, "empty response"), s.accept())
		}},
		{name: "caching_sha2 fast path", password: testPassword, plugin: pluginCachingSHA2, script: func(s *loginSession) error {
			return errors.Join(expect(matchesCachingSHA2(s.login.response, testPassword, testChallenge) && s.login.plugin == pluginCachingSHA2, "token"), s.send(more(3)), s.accept())
		}},
		{name: "caching_sha2 full login with RSA", password: testPassword, plugin: pluginCachingSHA2, script: func(s *loginSession) error {
			if err := s.send(more(4)); err != nil {
				return err
			}
			request, err := s.receive()
			if err := errors.Join(err, expect(bytes.Equal(request, []byte{2}), "key request"), s.send(more(key...))); err != nil {
				return err
			}
			sealed, err := s.receive()
			return errors.Join(err, expect(opensWithRSA(sealed, testPassword, testChallenge), "sealed password"), s.accept())
		}},
		{name: "caching_sha2 full login after a switch", password: testPassword, script: func(s *loginSession) error {
			reply, err := s.switchTo(pluginCachingSHA2, second+"\x00")
			if err := errors.Join(err, expect(matchesCachingSHA2(reply, testPassword, second), "token"), s.send(more(4))); err != nil {
				return err
			}
			_, err = s.receive()
			if err := errors.Join(err, s.send(more(key...))); err != nil {
				return err
			}
			sealed, err := s.receive()
			return errors.Join(err, expect(opensWithRSA(sealed, testPassword, second), "sealed password"), s.accept())
		}},
		{name: "caching_sha2 full login over TLS", password: testPassword, plugin: pluginCachingSHA2, secure: true, script: func(s *loginSession) error {
			if err := s.send(more(4)); err != nil {
				return err
			}
			reply, err := s.receive()
			return errors.Join(err, expect(string(reply) == testPassword+"\x00", "password"), s.accept())
		}},
		{name: "sha256 with RSA", password: testPassword, script: func(s *loginSession) error {
			reply, err := s.switchTo(pluginSHA256, second+"\x00")
			if err := errors.Join(err, expect(bytes.Equal(reply, []byte{1}), "key request"), s.send(more(key...))); err != nil {
				return err
			}
			sealed, err := s.receive()
			return errors.Join(err, expect(opensWithRSA(sealed, testPassword, second), "sealed password"), s.accept())
		}},
		{name: "sha256 over TLS", password: testPassword, plugin: pluginSHA256, secure: true, script: func(s *loginSession) error {
			return errors.Join(expect(string(s.login.response) == testPassword+"\x00", "password"), s.accept())
		}},
		{name: "ed25519", password: ed25519Password, script: func(s *loginSession) error {
			signature, err := s.switchTo(pluginEd25519, testNonce)
			verifier, decodeErr := base64.RawStdEncoding.DecodeString(ed25519Verifier)
			return errors.Join(err, decodeErr, expect(ed25519.Verify(verifier, []byte(testNonce), signature), "signature"), s.accept())
		}},
		{name: "cleartext over TLS", password: testPassword, secure: true, script: func(s *loginSession) error {
			reply, err := s.switchTo(pluginClear, "")
			return errors.Join(err, expect(string(reply) == testPassword+"\x00", "password"), s.accept())
		}},
		{name: "unknown default plugin and two switches", password: testPassword, plugin: "auth_gssapi_client", script: func(s *loginSession) error {
			err := expect(s.login.plugin == pluginNative, "native instead of an unknown plugin")
			_, first := s.switchTo(pluginEd25519, testNonce)
			reply, again := s.switchTo(pluginNative, second+"\x00")
			return errors.Join(err, first, again, expect(protocol.NativePasswordMatches(reply, testPassword, []byte(second)), "token"), s.accept())
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := loginServer{plugin: test.plugin, script: test.script}
			config := Config{User: "app", Password: test.password}
			if test.secure {
				server.tls, config.TLS = serverTLS(t, 0), trustingTLS()
			}
			address, result := server.start(t)
			config.Address = address
			c, err := Dial(context.Background(), config)
			serverErr, received := result()
			if err != nil || serverErr != nil {
				t.Fatalf("dial: %v, server: %v", err, serverErr)
			}
			_ = c.Close()
			if test.password != "" && bytes.Contains(received, []byte(test.password)) {
				t.Fatal("password crossed the network in cleartext")
			}
		})
	}
}

// tags: upstream_wire
func TestDialFailures(t *testing.T) {
	small, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	small.N.Rsh(small.N, 300)
	switchAnd := func(plugin, challenge string, then func(s *loginSession) error) func(s *loginSession) error {
		return func(s *loginSession) error {
			if _, err := s.switchTo(plugin, challenge); err != nil {
				return err
			}
			return then(s)
		}
	}
	offerKey := func(key []byte) func(s *loginSession) error {
		return switchAnd(pluginSHA256, testChallenge+"\x00", func(s *loginSession) error { return s.send(append([]byte{1}, key...)) })
	}
	tests := []struct {
		name   string
		server loginServer
		tls    *tls.Config
		check  func(t *testing.T, err error)
	}{
		{name: "access denied", server: loginServer{script: func(s *loginSession) error {
			return s.send(protocol.ErrorPayload(1045, "28000", "Access denied for user 'app' (using password: YES)"))
		}}, check: func(t *testing.T, err error) {
			var rejection *ServerError
			if !errors.As(err, &rejection) || rejection.Code != 1045 || rejection.State != "28000" || !strings.Contains(err.Error(), "Error 1045 (28000): Access denied") {
				t.Fatalf("err = %v", err)
			}
		}},
		{name: "disconnect after login", server: loginServer{script: func(*loginSession) error { return nil }}, check: func(t *testing.T, err error) {
			wantNetError(t, err, false)
		}},
		{name: "cleartext without TLS", server: loginServer{script: switchAnd(pluginClear, "", nil)}, check: func(t *testing.T, err error) {
			if !errors.Is(err, errClearPassword) {
				t.Fatalf("err = %v", err)
			}
		}},
		{name: "unknown plugin", server: loginServer{script: switchAnd("dialog", "", nil)}},
		{name: "old password", server: loginServer{script: func(s *loginSession) error { return s.send([]byte{0xfe}) }}},
		{name: "short challenge", server: loginServer{script: switchAnd(pluginNative, "short", nil)}},
		{name: "unrequested key", server: loginServer{script: func(s *loginSession) error { return s.send([]byte{1, 4}) }}},
		{name: "key is not PEM", server: loginServer{script: offerKey([]byte("nonsense"))}},
		{name: "key is not RSA", server: loginServer{script: offerKey(publicKeyPEM(t, &testCertificate().PrivateKey.(*ecdsa.PrivateKey).PublicKey))}},
		{name: "key is too small", server: loginServer{script: offerKey(publicKeyPEM(t, &small.PublicKey))}},
		{name: "endless login", server: loginServer{script: func(s *loginSession) error {
			for {
				if _, err := s.switchTo(pluginNative, testChallenge); err != nil {
					return err
				}
			}
		}}},
		{name: "data behind the final OK", server: loginServer{script: func(s *loginSession) error {
			_, err := s.stream.Write(newFrames(s.sequence).add(okPayload(0, 0, 2, 0), okPayload(0, 0, 2, 0)).data)
			return err
		}}},
		{name: "no TLS offered", tls: trustingTLS(), check: func(t *testing.T, err error) {
			if !errors.Is(err, ErrNoTLS) {
				t.Fatalf("err = %v", err)
			}
		}},
		{name: "untrusted certificate", server: loginServer{tls: serverTLS(t, 0)}, tls: &tls.Config{RootCAs: x509.NewCertPool()}, check: func(t *testing.T, err error) {
			var verification *tls.CertificateVerificationError
			if !errors.As(err, &verification) {
				t.Fatalf("err = %v", err)
			}
		}},
		{name: "plaintext injected before TLS", server: loginServer{tls: serverTLS(t, 0), afterGreet: []byte{1, 2, 3}}, tls: trustingTLS()},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			address, result := test.server.start(t)
			c, err := Dial(context.Background(), Config{Address: address, User: "app", Password: testPassword, TLS: test.tls})
			if err == nil {
				_ = c.Close()
				t.Fatal("dial succeeded")
			}
			_, received := result()
			if strings.Contains(err.Error(), testPassword) || bytes.Contains(received, []byte(testPassword)) {
				t.Fatalf("password leaked: %v", err)
			}
			if test.tls != nil && bytes.Contains(received, []byte("app\x00")) {
				t.Fatal("login data was sent before TLS")
			}
			if test.check != nil {
				test.check(t, err)
			}
		})
	}
}

// tags: upstream_wire
func TestDialPlaintextFallback(t *testing.T) {
	address, result := loginServer{script: (*loginSession).accept}.start(t)
	c, err := Dial(context.Background(), Config{Address: address, User: "app", Password: testPassword, TLS: trustingTLS(), AllowPlaintextFallback: true})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err, _ := result(); err != nil {
		t.Fatal(err)
	}
}

// tags: upstream_wire
func TestDialErrorInsteadOfGreeting(t *testing.T) {
	for state, payload := range map[string][]byte{
		"HY000": append([]byte{0xff, 0x10, 0x04}, "Too many connections"...),
		"08004": protocol.ErrorPayload(1040, "08004", "Too many connections"),
	} {
		c := newConn(&memoryConn{input: newFrames(0).add(payload).data})
		err := c.handshake(context.Background(), Config{})
		var rejection *ServerError
		if !errors.As(err, &rejection) || *rejection != (ServerError{Code: 1040, State: state, Message: "Too many connections"}) {
			t.Fatalf("err = %v", err)
		}
	}
}

// tags: upstream_wire
func TestDialNetworkFailures(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String() // accepts, but never greets
	t.Cleanup(func() { _ = listener.Close() })

	started := time.Now()
	_, err = Dial(context.Background(), Config{Address: address, DialTimeout: 50 * time.Millisecond})
	wantNetError(t, err, true)
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(started) > 5*time.Second {
		t.Fatalf("err = %v after %s", err, time.Since(started))
	}

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(30*time.Millisecond, cancel)
	if _, err = Dial(ctx, Config{Address: address}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}

	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	refused := closed.Addr().String()
	_ = closed.Close()
	_, err = Dial(context.Background(), Config{Address: refused})
	wantNetError(t, err, false)

	if _, err = Dial(context.Background(), Config{Address: address, User: "a\x00b"}); err == nil {
		t.Fatal("NUL in user name accepted")
	}
}

// tags: upstream_wire
func TestHandshakeDisconnectAtEveryByte(t *testing.T) {
	script := newFrames(0).add(greetingPayload(testServerVersion, pluginCachingSHA2, testChallenge, offeredByServer))
	script.sequence = 2
	script.add([]byte{1, 3}, okPayload(0, 0, 2, 0))
	for cut := range script.data {
		c := newConn(&memoryConn{input: script.data[:cut], chunk: 1})
		err := c.handshake(context.Background(), Config{User: "app", Password: testPassword})
		wantNetError(t, err, false)
		if !errors.Is(err, io.ErrUnexpectedEOF) || !c.Broken() || strings.Contains(err.Error(), testPassword) {
			t.Fatalf("cut %d: err=%v broken=%t", cut, err, c.Broken())
		}
	}
	c := newConn(&memoryConn{input: script.data, chunk: 1})
	if err := c.handshake(context.Background(), Config{User: "app", Password: testPassword}); err != nil {
		t.Fatal(err)
	}
}

// tags: upstream_wire, failure_recovery
func TestDialTCPTriesAgainBesideASilentAttempt(t *testing.T) {
	const again = 10 * time.Millisecond
	refused := errors.New("refused")
	var running, most, calls atomic.Int32
	// silent waits like an attempt whose packets nobody receives.
	silent := func(ctx context.Context) (net.Conn, error) {
		most.Store(max(most.Load(), running.Add(1)))
		defer running.Add(-1)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	settled := func() {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); running.Load() != 0; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%d attempts still run", running.Load())
			}
		}
	}

	ours, theirs := net.Pipe()
	conn, err := dialTCP(context.Background(), again, func(ctx context.Context) (net.Conn, error) {
		if calls.Add(1) < 5 {
			return silent(ctx)
		}
		return ours, nil
	})
	if err != nil || conn != ours {
		t.Fatalf("got %v %v", conn, err)
	}
	if settled(); most.Load() > 3 { // one more may still be stopping
		t.Fatalf("%d attempts at once", most.Load())
	}
	_ = theirs.Close()

	calls.Store(0)
	if _, err = dialTCP(context.Background(), again, func(ctx context.Context) (net.Conn, error) {
		if calls.Add(1) == 1 {
			return silent(ctx)
		}
		return nil, refused
	}); !errors.Is(err, refused) {
		t.Fatalf("the refusal was not reported: %v", err)
	}
	settled()

	if _, err = dialTCP(context.Background(), time.Hour, func(context.Context) (net.Conn, error) { return nil, refused }); !errors.Is(err, refused) {
		t.Fatalf("the refusal was not reported at once: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*again)
	defer cancel()
	_, err = dialTCP(ctx, again, silent)
	wantNetError(t, err, true)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	settled()

	// A connection that comes too late is closed.
	ctx, cancel = context.WithCancel(context.Background())
	late, other := net.Pipe()
	release := make(chan struct{})
	time.AfterFunc(again, cancel)
	if _, err = dialTCP(ctx, time.Hour, func(context.Context) (net.Conn, error) { <-release; return late, nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	close(release)
	_ = other.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err = other.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("the late connection was not closed: %v", err)
	}
}
