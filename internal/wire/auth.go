package wire

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1" // #nosec G505 -- required by the MySQL RSA password exchange.
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"

	"filippo.io/edwards25519"

	protocol "github.com/podopodo/db_accelerator/internal/protocol/mysql"
)

const (
	pluginNative      = protocol.NativePasswordPlugin
	pluginCachingSHA2 = "caching_sha2_password"
	pluginSHA256      = "sha256_password"
	pluginEd25519     = "client_ed25519"
	pluginClear       = "mysql_clear_password"

	scrambleBytes = 20
	ed25519Nonce  = 32

	cachingSHA2FastOK     byte = 3
	cachingSHA2FullAuth   byte = 4
	cachingSHA2RequestKey byte = 2
	sha256RequestKey      byte = 1

	// MariaDB accounts may list several plugins and try them in turn.
	maxLoginPackets = 16
	minRSABits      = 1024
	maxRSABits      = 16384
)

var errClearPassword = errors.New("wire: server asked for a cleartext password on an unencrypted connection")

// authenticator answers the server's login challenges.
type authenticator struct {
	password  string
	secure    bool // the stream is encrypted
	plugin    string
	challenge []byte
	wantsKey  bool // a public key was requested
}

// tags: upstream_wire
// authenticate exchanges login packets until the server accepts or rejects.
func (c *Conn) authenticate(login *authenticator) error {
	for packet := 0; packet < maxLoginPackets; packet++ {
		payload, err := c.readLoginPacket()
		if err != nil {
			return err
		}
		var reply []byte
		answer := true
		switch payload[0] {
		case markerOK:
			accepted, err := parseOK(payload)
			if err != nil {
				return c.fail(err)
			}
			c.status = accepted.status
			if c.read != c.write {
				return c.fail(violation("server sent data after accepting the login"))
			}
			return nil
		case markerERR:
			rejection, err := parseServerError(payload)
			if err != nil {
				return c.fail(err)
			}
			return c.fail(fmt.Errorf("wire: login: %w", rejection))
		case markerEOF:
			if len(payload) == 1 {
				return c.fail(errors.New("wire: server requires the unsupported pre-4.1 password method"))
			}
			plugin, challenge, _ := cutNUL(payload[1:])
			login.plugin = plugin
			login.challenge = append([]byte(nil), challenge...)
			login.wantsKey = false
			reply, err = login.respond()
		case markerAuthMore:
			reply, answer, err = login.advance(payload[1:])
		default:
			err = violation("unexpected login packet 0x%02x", payload[0])
		}
		if err != nil {
			return c.fail(err)
		}
		if answer {
			if err := c.writeMessage(reply, 0); err != nil {
				return err
			}
		}
	}
	return c.fail(violation("login did not finish"))
}

// tags: upstream_wire
// initial answers the challenge in the greeting. The server's default plugin
// is only a hint, so one that cannot be answered here is replaced by the
// native method and the server switches to the account's own plugin.
func (a *authenticator) initial() ([]byte, error) {
	switch a.plugin {
	case pluginCachingSHA2, pluginSHA256:
	default:
		a.plugin = pluginNative
	}
	return a.respond()
}

// tags: upstream_wire
// respond computes the first answer for the current plugin and challenge.
func (a *authenticator) respond() ([]byte, error) {
	switch a.plugin {
	case pluginNative:
		scramble, err := a.scramble(scrambleBytes)
		if err != nil {
			return nil, err
		}
		return protocol.NativePasswordToken(a.password, scramble), nil
	case pluginCachingSHA2:
		scramble, err := a.scramble(scrambleBytes)
		if err != nil {
			return nil, err
		}
		return cachingSHA2Token(a.password, scramble), nil
	case pluginSHA256:
		if a.secure || a.password == "" {
			return a.cleartext(), nil
		}
		a.wantsKey = true
		return []byte{sha256RequestKey}, nil
	case pluginEd25519:
		nonce, err := a.scramble(ed25519Nonce)
		if err != nil {
			return nil, err
		}
		return ed25519Signature(a.password, nonce)
	case pluginClear:
		if !a.secure {
			return nil, errClearPassword
		}
		return a.cleartext(), nil
	default:
		return nil, fmt.Errorf("wire: wrong password, or the account needs the unsupported authentication plugin %.64q", a.plugin)
	}
}

// tags: upstream_wire
// advance handles AuthMoreData. answer is false when the server sends the next
// packet without waiting for a reply.
func (a *authenticator) advance(data []byte) (reply []byte, answer bool, err error) {
	if a.wantsKey {
		a.wantsKey = false
		reply, err = a.encrypted(data)
		return reply, true, err
	}
	if a.plugin == pluginCachingSHA2 && len(data) == 1 {
		switch data[0] {
		case cachingSHA2FastOK:
			return nil, false, nil
		case cachingSHA2FullAuth:
			if a.secure {
				return a.cleartext(), true, nil
			}
			a.wantsKey = true
			return []byte{cachingSHA2RequestKey}, true, nil
		}
	}
	return nil, false, violation("unexpected data for authentication plugin %.64q", a.plugin)
}

// tags: upstream_wire
// scramble returns the challenge without the NUL that usually follows it.
func (a *authenticator) scramble(size int) ([]byte, error) {
	if len(a.challenge) != size && (len(a.challenge) != size+1 || a.challenge[size] != 0) {
		return nil, violation("%d byte challenge for authentication plugin %.64q", len(a.challenge), a.plugin)
	}
	return a.challenge[:size], nil
}

// tags: upstream_wire
func (a *authenticator) cleartext() []byte {
	return append([]byte(a.password), 0)
}

// tags: upstream_wire
// encrypted seals the password with the server's RSA key.
func (a *authenticator) encrypted(key []byte) ([]byte, error) {
	block, _ := pem.Decode(key)
	if block == nil {
		return nil, violation("server sent no public key")
	}
	parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("wire: server public key: %w", err)
	}
	public, ok := parsed.(*rsa.PublicKey)
	if !ok || public.N.BitLen() < minRSABits || public.N.BitLen() > maxRSABits {
		return nil, violation("unsuitable server public key")
	}
	scramble, err := a.scramble(scrambleBytes)
	if err != nil {
		return nil, err
	}
	masked := a.cleartext()
	for index := range masked {
		masked[index] ^= scramble[index%len(scramble)]
	}
	sealed, err := rsa.EncryptOAEP(sha1.New(), rand.Reader, public, masked, nil) // #nosec G401 -- fixed by the protocol.
	if err != nil {
		return nil, fmt.Errorf("wire: encrypt password: %w", err)
	}
	return sealed, nil
}

// tags: upstream_wire
// cachingSHA2Token is SHA256(password) XOR SHA256(SHA256(SHA256(password)), scramble).
func cachingSHA2Token(password string, scramble []byte) []byte {
	if password == "" {
		return nil
	}
	stage1 := sha256.Sum256([]byte(password))
	stage2 := sha256.Sum256(stage1[:])
	mask := sha256.Sum256(append(stage2[:], scramble...))
	for index := range mask {
		mask[index] ^= stage1[index]
	}
	return mask[:]
}

// tags: upstream_wire
// ed25519Signature signs nonce with a key derived from the password itself.
// MariaDB skips the seed hashing of standard Ed25519, so crypto/ed25519 cannot
// be used.
func ed25519Signature(password string, nonce []byte) ([]byte, error) {
	expanded := sha512.Sum512([]byte(password))
	secret, err := edwards25519.NewScalar().SetBytesWithClamping(expanded[:32])
	if err != nil {
		return nil, fmt.Errorf("wire: ed25519 key: %w", err)
	}
	public := new(edwards25519.Point).ScalarBaseMult(secret).Bytes()

	random, err := hashScalar(expanded[32:], nonce)
	if err != nil {
		return nil, err
	}
	commitment := new(edwards25519.Point).ScalarBaseMult(random).Bytes()
	binding, err := hashScalar(commitment, public, nonce)
	if err != nil {
		return nil, err
	}
	proof := edwards25519.NewScalar().MultiplyAdd(binding, secret, random)
	return append(commitment, proof.Bytes()...), nil
}

// tags: upstream_wire
func hashScalar(parts ...[]byte) (*edwards25519.Scalar, error) {
	hash := sha512.New()
	for _, part := range parts {
		_, _ = hash.Write(part)
	}
	scalar, err := edwards25519.NewScalar().SetUniformBytes(hash.Sum(nil))
	if err != nil {
		return nil, fmt.Errorf("wire: ed25519 scalar: %w", err)
	}
	return scalar, nil
}
