package mysql

import (
	"crypto/sha1" // #nosec G505 -- required by the MySQL native password wire protocol.
	"crypto/sha256"
	"crypto/subtle"
)

const (
	NativePasswordPlugin      = "mysql_native_password"
	CachingSHA2PasswordPlugin = "caching_sha2_password"
)

// CachingSHA2Verifier returns SHA256(SHA256(password)), which is enough to check
// a caching_sha2_password challenge without the plaintext.
// tags: client_protocol, auth
func CachingSHA2Verifier(password string) []byte {
	stage1 := sha256.Sum256([]byte(password))
	stage2 := sha256.Sum256(stage1[:])
	return stage2[:]
}

// CachingSHA2VerifierMatches checks a client token, which is
// SHA256(password) XOR SHA256(verifier, seed).
// tags: client_protocol, auth
func CachingSHA2VerifierMatches(response, verifier, seed []byte) bool {
	if len(response) != sha256.Size || len(verifier) != sha256.Size {
		return false
	}
	mask := sha256.Sum256(append(append([]byte(nil), verifier...), seed...))
	for index := range mask {
		mask[index] ^= response[index]
	}
	candidate := sha256.Sum256(mask[:])
	return subtle.ConstantTimeCompare(candidate[:], verifier) == 1
}

// CachingSHA2FastAuthPayload tells the client that its token was accepted and
// no full password exchange follows.
// tags: client_protocol, auth
func CachingSHA2FastAuthPayload() []byte { return []byte{0x01, 0x03} }

// NativePasswordToken implements the MySQL 4.1 native password challenge.
// SHA-1 is mandated by this legacy protocol and is not used for stored hashes.
// tags: client_protocol, auth
func NativePasswordToken(password string, seed []byte) []byte {
	if password == "" {
		return nil
	}
	stage1 := sha1.Sum([]byte(password)) // #nosec G401 -- protocol compatibility.
	stage2 := sha1.Sum(stage1[:])        // #nosec G401 -- protocol compatibility.
	challenge := make([]byte, 0, len(seed)+len(stage2))
	challenge = append(challenge, seed...)
	challenge = append(challenge, stage2[:]...)
	scramble := sha1.Sum(challenge) // #nosec G401 -- protocol compatibility.
	token := make([]byte, len(stage1))
	for index := range stage1 {
		token[index] = stage1[index] ^ scramble[index]
	}
	return token
}

// tags: client_protocol, auth
func NativePasswordMatches(response []byte, password string, seed []byte) bool {
	return NativePasswordVerifierMatches(response, NativePasswordVerifier(password), seed)
}

// NativePasswordVerifier returns the double-SHA-1 verifier required by the
// legacy mysql_native_password protocol. It avoids retaining plaintext in the
// protocol service but is not a general-purpose password hash.
// tags: client_protocol, auth
func NativePasswordVerifier(password string) []byte {
	if password == "" {
		return nil
	}
	stage1 := sha1.Sum([]byte(password)) // #nosec G401 -- protocol compatibility.
	stage2 := sha1.Sum(stage1[:])        // #nosec G401 -- protocol compatibility.
	return append([]byte(nil), stage2[:]...)
}

// tags: client_protocol, auth
func NativePasswordVerifierMatches(response, verifier, seed []byte) bool {
	if len(verifier) == 0 {
		return len(response) == 0
	}
	if len(response) != sha1.Size || len(verifier) != sha1.Size {
		return false
	}
	challenge := make([]byte, 0, len(seed)+len(verifier))
	challenge = append(challenge, seed...)
	challenge = append(challenge, verifier...)
	scramble := sha1.Sum(challenge) // #nosec G401 -- protocol compatibility.
	candidateStage1 := make([]byte, sha1.Size)
	for index := range candidateStage1 {
		candidateStage1[index] = response[index] ^ scramble[index]
	}
	candidateVerifier := sha1.Sum(candidateStage1) // #nosec G401 -- protocol compatibility.
	return subtle.ConstantTimeCompare(candidateVerifier[:], verifier) == 1
}
