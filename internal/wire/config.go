package wire

import (
	"crypto/tls"
	"fmt"
	"time"

	protocol "github.com/podopodo/db_accelerator/internal/protocol/mysql"
)

// Config describes one database endpoint and login.
type Config struct {
	Address  string // host:port, tcp
	User     string
	Password string `json:"-"`
	Database string // may be empty
	// TLS is the client policy; nil means plaintext. ServerName defaults to
	// the host in Address.
	TLS *tls.Config
	// AllowPlaintextFallback continues without encryption when TLS is set but
	// the server does not offer it.
	AllowPlaintextFallback bool
	// FoundRows negotiates CLIENT_FOUND_ROWS: UPDATE reports matched rows
	// instead of changed rows.
	FoundRows bool
	// CollationID is the handshake collation; 0 means 45, utf8mb4_general_ci.
	CollationID byte
	// DialTimeout covers TCP, TLS and authentication together. Zero leaves
	// only the caller's context as a limit.
	DialTimeout time.Duration
}

// tags: upstream_wire
// String describes the endpoint without revealing the password.
func (c Config) String() string {
	return fmt.Sprintf("wire.Config{Address:%q User:%q Database:%q TLS:%t FoundRows:%t}",
		c.Address, c.User, c.Database, c.TLS != nil, c.FoundRows)
}

// tags: upstream_wire
// GoString describes the endpoint without revealing the password.
func (c Config) GoString() string { return c.String() }

// tags: upstream_wire
func (c Config) collation() byte {
	if c.CollationID == 0 {
		return protocol.DefaultCharsetID
	}
	return c.CollationID
}
