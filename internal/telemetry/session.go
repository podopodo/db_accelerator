package telemetry

import "time"

// Session describes one connected client for the console.
type Session struct {
	ID          uint64    `json:"id"`
	Remote      string    `json:"remote"`
	Program     string    `json:"program,omitempty"` // as announced by the client library
	Schema      string    `json:"schema"`
	State       string    `json:"state"`             // idle, waiting, running, holding
	Holding     string    `json:"holding,omitempty"` // why it keeps a database connection
	Since       time.Time `json:"since"`             // start of the current state
	ConnectedAt time.Time `json:"connected_at"`
	Statements  uint64    `json:"statements"`
	Failed      uint64    `json:"failed"`
	Statement   string    `json:"statement,omitempty"` // digest of the current or last one
	Thread      uint32    `json:"thread,omitempty"`    // database thread id while it has a connection
}
