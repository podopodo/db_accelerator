//go:build !linux

package pollconn

import (
	"net"
	"time"
)

// Wrap returns connection unchanged: polling is implemented for Linux only.
// tags: network_polling
func Wrap(connection net.Conn) net.Conn { return connection }

// WrapClient is Wrap for the connection of a client.
// tags: network_polling
func WrapClient(connection net.Conn) net.Conn { return connection }

// tags: network_polling
func cpuTime() time.Duration { return 0 }

// cpuLimit is unknown, so Go's own choice of processors stays.
// tags: network_polling, server_boot
func cpuLimit() float64 { return 0 }
