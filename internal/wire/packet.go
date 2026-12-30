package wire

import (
	"encoding/binary"

	protocol "github.com/podopodo/db_accelerator/internal/protocol/mysql"
)

// Response markers and limits.
const (
	markerOK       byte = 0x00
	markerAuthMore byte = 0x01
	markerInfile   byte = 0xfb
	markerEOF      byte = 0xfe
	markerERR      byte = 0xff

	// An EOF packet is shorter than this; anything longer that starts with
	// markerEOF is a row whose first column has an 8-byte length.
	eofPayloadLimit = 9
	maxErrorMessage = 4 << 10
	defaultState    = "HY000"

	statusMoreResults  uint16 = 0x0008
	statusCursorExists uint16 = 0x0040

	commandResetConnection byte = 0x1f

	headerBytes = protocol.HeaderBytes
)

// tags: upstream_wire
// parseServerError decodes an ERR payload. The SQL state is absent when the
// server rejects a connection before capabilities are negotiated.
func parseServerError(payload []byte) (*ServerError, error) {
	if len(payload) < 3 || payload[0] != markerERR {
		return nil, violation("malformed error packet")
	}
	result := &ServerError{Code: binary.LittleEndian.Uint16(payload[1:]), State: defaultState}
	message := payload[3:]
	if len(message) >= 6 && message[0] == '#' {
		result.State = string(message[1:6])
		message = message[6:]
	}
	result.Message = string(message[:min(len(message), maxErrorMessage)])
	return result, nil
}

// tags: upstream_wire
// lengthEncoded decodes a length-encoded integer and the bytes it occupies.
func lengthEncoded(data []byte) (value uint64, size int, ok bool) {
	if len(data) == 0 {
		return 0, 0, false
	}
	switch first := data[0]; first {
	case 0xfb, 0xff:
		return 0, 0, false
	case 0xfc:
		size = 3
	case 0xfd:
		size = 4
	case 0xfe:
		size = 9
	default:
		return uint64(first), 1, true
	}
	if len(data) < size {
		return 0, 0, false
	}
	for index := size - 1; index > 0; index-- {
		value = value<<8 | uint64(data[index])
	}
	return value, size, true
}

// okPacket holds the fields of an OK payload.
type okPacket struct {
	affectedRows uint64
	lastInsertID uint64
	status       uint16
	warnings     uint16
}

// tags: upstream_wire
func parseOK(payload []byte) (okPacket, error) {
	var packet okPacket
	if len(payload) == 0 || payload[0] != markerOK {
		return packet, violation("malformed OK packet")
	}
	rest := payload[1:]
	affected, size, ok := lengthEncoded(rest)
	if !ok {
		return packet, violation("malformed OK packet")
	}
	rest = rest[size:]
	inserted, size, ok := lengthEncoded(rest)
	if !ok || len(rest) < size+4 {
		return packet, violation("malformed OK packet")
	}
	rest = rest[size:]
	packet.affectedRows = affected
	packet.lastInsertID = inserted
	packet.status = binary.LittleEndian.Uint16(rest)
	packet.warnings = binary.LittleEndian.Uint16(rest[2:])
	return packet, nil
}
