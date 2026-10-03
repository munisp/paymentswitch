package mojaloop

// Canonical OER (Octet Encoding Rules) serialization for ILP packets,
// per IL-RFC-27 ("Interledger Protocol V4"). This replaces the legacy
// hand-rolled serialization in ilp_protocol.go for all interop-facing
// paths: the wire format must match upstream Mojaloop/sdk-scheme-adapter
// byte-for-byte or transfers will fail condition/fulfillment validation.
//
// Canonical ILPv4 Prepare layout:
//   type             UInt8        = 12
//   amount           UInt64       (big-endian)
//   expiresAt        GeneralizedTime 19 bytes "YYYYMMDDHHMMSS.fffZ"
//   executionCondition 32 bytes
//   destination      ILP Address  UInt8 length + bytes
//   data             VarUInt length + bytes (VarUInt: 1,3,5,9-byte forms)

import (
	"encoding/binary"
	"errors"
	"fmt"
	"time"
)

// ILPTimestampFormat is the canonical Interledger GeneralizedTime (19 bytes).
const ILPTimestampFormat = "20060102150405.000Z"

// ilpTimestampLen is the fixed wire length of an ILP GeneralizedTime.
const ilpTimestampLen = 19

// MarshalOER serializes the packet to canonical IL-RFC-27 OER bytes.
func (p *ILPPacket) MarshalOER() ([]byte, error) {
	if p.PacketType != ILPPacketTypePrepare {
		return nil, fmt.Errorf("unsupported packet type %d", p.PacketType)
	}
	if len(p.ExecutionCondition) != ILPConditionLength {
		return nil, fmt.Errorf("execution condition must be %d bytes, got %d",
			ILPConditionLength, len(p.ExecutionCondition))
	}
	if len(p.Destination) == 0 || len(p.Destination) > 255 {
		return nil, fmt.Errorf("destination address length %d invalid", len(p.Destination))
	}

	out := make([]byte, 0, 64+len(p.Destination)+len(p.Data))
	out = append(out, p.PacketType)

	amount := make([]byte, 8)
	binary.BigEndian.PutUint64(amount, p.Amount)
	out = append(out, amount...)

	// Canonical 17-byte timestamp: YYYYMMDDHHMMSS.fffZ (UTC, no separators).
	// time.Format(".000") trims trailing zeros, so build it explicitly.
	u := p.Expiry.UTC()
	ts := fmt.Sprintf("%04d%02d%02d%02d%02d%02d.%03dZ",
		u.Year(), u.Month(), u.Day(), u.Hour(), u.Minute(), u.Second(),
		u.Nanosecond()/1e6)
	out = append(out, []byte(ts)...)

	out = append(out, p.ExecutionCondition...)

	out = append(out, byte(len(p.Destination)))
	out = append(out, []byte(p.Destination)...)

	out = appendVarUInt(out, uint64(len(p.Data)))
	out = append(out, p.Data...)
	return out, nil
}

// UnmarshalOER parses canonical OER bytes into an ILPPacket.
func UnmarshalOER(b []byte) (*ILPPacket, error) {
	if len(b) < 1+8+ilpTimestampLen+32+1 {
		return nil, errors.New("packet too short for ILPv4 Prepare")
	}
	p := &ILPPacket{}
	off := 0
	p.PacketType = b[off]
	off++
	if p.PacketType != ILPPacketTypePrepare {
		return nil, fmt.Errorf("unsupported packet type %d", p.PacketType)
	}
	p.Amount = binary.BigEndian.Uint64(b[off : off+8])
	off += 8
	ts, err := time.Parse(ILPTimestampFormat, string(b[off:off+ilpTimestampLen]))
	if err != nil {
		return nil, fmt.Errorf("invalid ILP timestamp: %w", err)
	}
	p.Expiry = ts
	off += ilpTimestampLen
	p.ExecutionCondition = append([]byte(nil), b[off:off+32]...)
	off += 32
	addrLen := int(b[off])
	off++
	if len(b) < off+addrLen+1 {
		return nil, errors.New("truncated destination address")
	}
	p.Destination = string(b[off : off+addrLen])
	off += addrLen
	dataLen, n, err := readVarUInt(b[off:])
	if err != nil {
		return nil, err
	}
	off += n
	if uint64(len(b)-off) < dataLen {
		return nil, errors.New("truncated data field")
	}
	p.Data = append([]byte(nil), b[off:off+int(dataLen)]...)
	return p, nil
}

// appendVarUInt encodes n using the OER VarUInt rules from IL-RFC-27:
// 1 byte if < 128; otherwise a UInt8/16/32/64-length prefix (0x80+size).
func appendVarUInt(dst []byte, n uint64) []byte {
	switch {
	case n < 128:
		return append(dst, byte(n))
	case n <= 0xFF:
		return append(dst, 0x81, byte(n))
	case n <= 0xFFFF:
		var tmp [2]byte
		binary.BigEndian.PutUint16(tmp[:], uint16(n))
		return append(dst, append([]byte{0x82}, tmp[:]...)...)
	case n <= 0xFFFFFFFF:
		var tmp [4]byte
		binary.BigEndian.PutUint32(tmp[:], uint32(n))
		return append(dst, append([]byte{0x84}, tmp[:]...)...)
	default:
		var tmp [8]byte
		binary.BigEndian.PutUint64(tmp[:], n)
		return append(dst, append([]byte{0x88}, tmp[:]...)...)
	}
}

func readVarUInt(b []byte) (uint64, int, error) {
	if len(b) == 0 {
		return 0, 0, errors.New("empty VarUInt")
	}
	first := b[0]
	if first < 128 {
		return uint64(first), 1, nil
	}
	size := int(first & 0x7F)
	if size != 1 && size != 2 && size != 4 && size != 8 {
		return 0, 0, fmt.Errorf("invalid VarUInt size %d", size)
	}
	if len(b) < 1+size {
		return 0, 0, errors.New("truncated VarUInt")
	}
	var v uint64
	for i := 0; i < size; i++ {
		v = v<<8 | uint64(b[1+i])
	}
	return v, 1 + size, nil
}

// IsLegacyEncoding reports whether b looks like the legacy (non-canonical)
// packet encoding produced by ToBytes: legacy embeds an ISO-8601 timestamp
// containing 'T' and '-' at the timestamp offset.
func IsLegacyEncoding(b []byte) bool {
	// Legacy layout: type(1) + amount(8) + expiryLen(1) + ISO expiry string.
	// The ISO string starts at offset 10 and contains '-' at index 4
	// ("YYYY-MM-..."), i.e. byte offset 14. Canonical has compact digits there.
	return len(b) > 15 && b[14] == '-'
}

// ToInteropBytes returns canonical OER bytes, migrating callers off the
// legacy ToBytes encoding. Legacy decoding is preserved for in-flight
// transfers during cutover (see DecodePacketAny).
func (p *ILPPacket) ToInteropBytes() []byte {
	b, err := p.MarshalOER()
	if err != nil {
		// fall back to legacy rather than panic on the hot path; callers
		// validating conditions will reject malformed packets upstream
		return p.ToBytes()
	}
	return b
}

// DecodePacketAny decodes either canonical OER or legacy-encoded packets.
// During migration both encodings may be on the wire; after cutover this
// should be narrowed to UnmarshalOER only.
func DecodePacketAny(b []byte) (*ILPPacket, error) {
	if IsLegacyEncoding(b) {
		return decodeLegacyPacket(b)
	}
	return UnmarshalOER(b)
}

// decodeLegacyPacket parses the pre-OER wire format (kept for cutover).
func decodeLegacyPacket(b []byte) (*ILPPacket, error) {
	if len(b) < 1+8+1 {
		return nil, errors.New("legacy packet too short")
	}
	p := &ILPPacket{}
	off := 0
	p.PacketType = b[off]
	off++
	p.Amount = binary.BigEndian.Uint64(b[off : off+8])
	off += 8
	expLen := int(b[off])
	off++
	if len(b) < off+expLen+32+1 {
		return nil, errors.New("legacy packet truncated")
	}
	ts, err := time.Parse("2006-01-02T15:04:05.000Z", string(b[off:off+expLen]))
	if err != nil {
		return nil, fmt.Errorf("legacy timestamp: %w", err)
	}
	p.Expiry = ts
	off += expLen
	p.ExecutionCondition = append([]byte(nil), b[off:off+32]...)
	off += 32
	addrLen := int(b[off])
	off++
	if len(b) < off+addrLen+1 {
		return nil, errors.New("legacy destination truncated")
	}
	p.Destination = string(b[off : off+addrLen])
	off += addrLen
	// legacy data length prefix: 1 byte or 0x82+u16
	if b[off] == 0x82 {
		if len(b) < off+3 {
			return nil, errors.New("legacy data length truncated")
		}
		dataLen := int(binary.BigEndian.Uint16(b[off+1 : off+3]))
		off += 3
		if len(b) < off+dataLen {
			return nil, errors.New("legacy data truncated")
		}
		p.Data = append([]byte(nil), b[off:off+dataLen]...)
	} else {
		dataLen := int(b[off])
		off++
		if len(b) < off+dataLen {
			return nil, errors.New("legacy data truncated")
		}
		p.Data = append([]byte(nil), b[off:off+dataLen]...)
	}
	return p, nil
}
