// Package iso8583 terminates POS acquirer connections speaking ISO 8583
// (NIBSS profile) and translates them into the platform's canonical
// transaction model consumed by the Fluvio pipeline. This is the edge the
// scaffold was missing: real terminals speak ISO 8583, not JSON REST.
//
// NIBSS profile: 1987 flavor, ASCII, 2-byte length header, 64-bit primary
// bitmap (+ secondary when bit 1 set). Fields are packed per the NIBSS POS
// specification — MTI + bitmap + data elements.
//
// Security boundary: this package parses the wire format and routes by MTI.
// PIN block decryption, EMV kernel validation, and DUKPT key management live
// in an HSM behind the PinService interface — never in software here.
package iso8583

import (
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Message Type Indicators we terminate
const (
	MTIAuthorizationRequest   = "0100" // purchase auth
	MTIAuthorizationResponse  = "0110"
	MTIFinancialRequest       = "0200" // purchase (financial)
	MTIFinancialResponse      = "0210"
	MTIReversalRequest        = "0400"
	MTIReversalResponse       = "0410"
	MTIReconciliationRequest  = "0500"
	MTIReconciliationResponse = "0510"
	MTINetworkMgmtRequest     = "0800" // sign-on/echo/key exchange
	MTINetworkMgmtResponse    = "0810"
)

// Data elements (NIBSS profile, ISO 8583:1987)
const (
	DE2PAN            = 2
	DE3ProcessingCode = 3
	DE4Amount         = 4 // minor units, 12 digits
	DE7TransmissionDT = 7 // MMDDhhmmss
	DE11STAN          = 11
	DE12LocalTime     = 12
	DE13LocalDate     = 13
	DE14Expiry        = 14
	DE22POSEntryMode  = 22 // 051 chip, 021 magstripe, 012 manual
	DE24NII           = 24
	DE25ServiceCond   = 25
	DE26CaptureCode   = 26
	DE32AcquirerID    = 32
	DE35Track2        = 35
	DE37RRN           = 37 // retrieval reference number — the reconciliation key
	DE38AuthCode      = 38
	DE39ResponseCode  = 39
	DE41TerminalID    = 41
	DE42MerchantID    = 42
	DE43MerchantLoc   = 43
	DE49Currency      = 49 // ISO-4217 numeric
	DE52PINBlock      = 52 // → HSM, never logged
	DE55EMVData       = 55 // ICC tags → EMV kernel
	DE123POSDataCode  = 123
)

// Processing codes (DE3 first two digits)
const (
	PCPurchase = "00"
	PCCashback = "09"
	PCBalance  = "31"
	PCRefund   = "20"
)

var (
	ErrShortMessage = errors.New("iso8583: message shorter than header")
	ErrBadBitmap    = errors.New("iso8583: malformed bitmap")
	ErrMissingDE    = errors.New("iso8583: mandatory data element absent")
	ErrBadMTI       = errors.New("iso8583: unsupported MTI")
	ErrLengthPrefix = errors.New("iso8583: bad 2-byte length prefix")
)

// Message is a parsed ISO 8583 message: MTI + present data elements.
type Message struct {
	MTI    string
	Fields map[int]string
}

// ── Bitmap ─────────────────────────────────────────────────────

type bitmap struct {
	primary   uint64
	secondary uint64
	hasSecond bool
}

func (b bitmap) present(de int) bool {
	if de < 1 || de > 128 {
		return false
	}
	if de <= 64 {
		return b.primary&(1<<(64-de)) != 0
	}
	return b.hasSecond && b.secondary&(1<<(128-de)) != 0
}

func (b *bitmap) set(de int) {
	if de <= 64 {
		b.primary |= 1 << (64 - de)
		if de == 1 {
			b.hasSecond = true
		}
	} else {
		b.hasSecond = true
		b.primary |= 1 << 63 // bit 1
		b.secondary |= 1 << (128 - de)
	}
}

func (b bitmap) bytes() []byte {
	out := make([]byte, 8)
	binary.BigEndian.PutUint64(out, b.primary)
	if b.hasSecond {
		sec := make([]byte, 8)
		binary.BigEndian.PutUint64(sec, b.secondary)
		out = append(out, sec...)
	}
	return out
}

func parseBitmap(data []byte) (bitmap, int, error) {
	if len(data) < 8 {
		return bitmap{}, 0, ErrBadBitmap
	}
	b := bitmap{primary: binary.BigEndian.Uint64(data[:8])}
	n := 8
	if b.primary&(1<<63) != 0 { // bit 1 → secondary present
		if len(data) < 16 {
			return bitmap{}, 0, ErrBadBitmap
		}
		b.secondary = binary.BigEndian.Uint64(data[8:16])
		b.hasSecond = true
		n = 16
	}
	return b, n, nil
}

// ── Field lengths (NIBSS 1987 profile; LLVAR/LLLVAR = length-prefixed) ──

// deLen returns fixed length, or -2/-3 for LLVAR/LLLVAR.
func deLen(de int) int {
	switch de {
	case DE2PAN, DE32AcquirerID:
		return -2 // LLVAR
	case DE35Track2:
		return -2
	case DE48:
		return -3 // LLLVAR
	case DE55EMVData, DE123POSDataCode:
		return -3
	case DE3ProcessingCode:
		return 6
	case DE4Amount:
		return 12
	case DE7TransmissionDT:
		return 10
	case DE11STAN:
		return 6
	case DE12LocalTime:
		return 6
	case DE13LocalDate:
		return 4
	case DE14Expiry:
		return 4
	case DE22POSEntryMode:
		return 3
	case DE24NII:
		return 3
	case DE25ServiceCond, DE26CaptureCode:
		return 2
	case DE37RRN:
		return 12
	case DE38AuthCode:
		return 6
	case DE39ResponseCode:
		return 2
	case DE41TerminalID:
		return 8
	case DE42MerchantID:
		return 15
	case DE43MerchantLoc:
		return 40
	case DE49Currency:
		return 3
	case DE52PINBlock:
		return 16 // 8 bytes hex-encoded
	default:
		return 0 // unknown
	}
}

const DE48 = 48 // additional data, LLLVAR

// ── Unpack ─────────────────────────────────────────────────────

// Unpack parses a full ISO 8583 message body (MTI onward, no length prefix).
func Unpack(data []byte) (*Message, error) {
	if len(data) < 4+8 {
		return nil, ErrShortMessage
	}
	m := &Message{MTI: string(data[:4]), Fields: make(map[int]string)}
	bm, hdrLen, err := parseBitmap(data[4:])
	if err != nil {
		return nil, err
	}
	pos := 4 + hdrLen

	for de := 2; de <= 128; de++ {
		if !bm.present(de) {
			continue
		}
		l := deLen(de)
		if l == 0 {
			return nil, fmt.Errorf("iso8583: unknown DE%d present", de)
		}
		var val string
		if l > 0 {
			if pos+l > len(data) {
				return nil, fmt.Errorf("iso8583: DE%d overruns message", de)
			}
			val = string(data[pos : pos+l])
			pos += l
		} else {
			ndigits := -l // 2 or 3
			if pos+ndigits > len(data) {
				return nil, fmt.Errorf("iso8583: DE%d length prefix overruns", de)
			}
			n, err := strconv.Atoi(string(data[pos : pos+ndigits]))
			if err != nil {
				return nil, fmt.Errorf("iso8583: DE%d bad length prefix", de)
			}
			pos += ndigits
			if pos+n > len(data) {
				return nil, fmt.Errorf("iso8583: DE%d value overruns", de)
			}
			val = string(data[pos : pos+n])
			pos += n
		}
		m.Fields[de] = val
	}
	return m, nil
}

// Pack serializes the message (MTI + bitmap + fields, no length prefix).
func (m *Message) Pack() ([]byte, error) {
	var bm bitmap
	for de := range m.Fields {
		bm.set(de)
	}
	var b strings.Builder
	b.WriteString(m.MTI)
	hdr := bm.bytes()
	body := strings.Builder{}
	for de := 2; de <= 128; de++ {
		v, ok := m.Fields[de]
		if !ok {
			continue
		}
		l := deLen(de)
		if l < 0 {
			body.WriteString(fmt.Sprintf("%0*d", -l, len(v)))
		}
		body.WriteString(v)
	}
	out := append([]byte(b.String()), hdr...)
	return append(out, []byte(body.String())...), nil
}

// ── Frame (2-byte length prefix, NIBSS wire format) ────────────

// ReadFrame strips and validates the 2-byte big-endian length prefix.
func ReadFrame(data []byte) ([]byte, error) {
	if len(data) < 2 {
		return nil, ErrLengthPrefix
	}
	n := int(binary.BigEndian.Uint16(data[:2]))
	if n == 0 || 2+n > len(data) {
		return nil, fmt.Errorf("%w: declared %d, have %d", ErrLengthPrefix, n, len(data)-2)
	}
	return data[2 : 2+n], nil
}

// WriteFrame prepends the length prefix.
func WriteFrame(body []byte) []byte {
	out := make([]byte, 2+len(body))
	binary.BigEndian.PutUint16(out, uint16(len(body)))
	copy(out[2:], body)
	return out
}

// ── Canonical translation ──────────────────────────────────────

// CanonicalTransaction is what the Fluvio pipeline consumes — the internal
// model the scaffold already had, now fed from the ISO 8583 edge.
type CanonicalTransaction struct {
	TerminalID     string
	MerchantID     string
	STAN           string
	RRN            string // the real reconciliation key
	AuthCode       string
	AmountKobo     int64
	Currency       string
	ProcessingCode string
	POSEntryMode   string // 051 chip / 021 magstripe / 012 manual
	PANMasked      string // masked: first6+****+last4, never full PAN
	AcquirerID     string
	LocalTimestamp string
	HasEMV         bool
	HasPIN         bool
	MTI            string
}

// Response codes (DE39)
const (
	RCApproved          = "00"
	RCInsufficientFunds = "51"
	RCInvalidPIN        = "55"
	RCSystemMalfunction = "96"
)

// ToCanonical translates a parsed request into the internal model.
// PIN block (DE52) and full PAN (DE2) never propagate — PAN is masked.
func (m *Message) ToCanonical() (*CanonicalTransaction, error) {
	if m.Fields[DE41TerminalID] == "" || m.Fields[DE11STAN] == "" || m.Fields[DE37RRN] == "" {
		return nil, ErrMissingDE
	}
	var kobo int64
	if amt := m.Fields[DE4Amount]; amt != "" {
		kobo, _ = strconv.ParseInt(strings.TrimLeft(amt, "0"), 10, 64)
	}
	return &CanonicalTransaction{
		TerminalID:     strings.TrimSpace(m.Fields[DE41TerminalID]),
		MerchantID:     strings.TrimSpace(m.Fields[DE42MerchantID]),
		STAN:           m.Fields[DE11STAN],
		RRN:            strings.TrimSpace(m.Fields[DE37RRN]),
		AuthCode:       strings.TrimSpace(m.Fields[DE38AuthCode]),
		AmountKobo:     kobo,
		Currency:       m.Fields[DE49Currency],
		ProcessingCode: m.Fields[DE3ProcessingCode],
		POSEntryMode:   m.Fields[DE22POSEntryMode],
		PANMasked:      maskPAN(m.Fields[DE2PAN]),
		AcquirerID:     m.Fields[DE32AcquirerID],
		LocalTimestamp: m.Fields[DE12LocalTime] + m.Fields[DE13LocalDate],
		HasEMV:         m.Fields[DE55EMVData] != "",
		HasPIN:         m.Fields[DE52PINBlock] != "",
		MTI:            m.MTI,
	}, nil
}

func maskPAN(pan string) string {
	if len(pan) < 10 {
		return "****"
	}
	return pan[:6] + strings.Repeat("*", len(pan)-10) + pan[len(pan)-4:]
}

// BuildResponse constructs the paired response (0100→0110, 0200→0210, …)
// echoing the reconciliation keys (STAN, RRN, terminal) and setting DE39.
func (m *Message) BuildResponse(respCode, authCode string) (*Message, error) {
	respMTI, err := responseMTI(m.MTI)
	if err != nil {
		return nil, err
	}
	resp := &Message{MTI: respMTI, Fields: make(map[int]string)}
	// echo the fields the acquirer reconciles on
	for _, de := range []int{DE2PAN, DE3ProcessingCode, DE4Amount, DE7TransmissionDT,
		DE11STAN, DE12LocalTime, DE13LocalDate, DE22POSEntryMode, DE24NII,
		DE32AcquirerID, DE37RRN, DE41TerminalID, DE42MerchantID, DE49Currency} {
		if v, ok := m.Fields[de]; ok {
			resp.Fields[de] = v
		}
	}
	resp.Fields[DE39ResponseCode] = respCode
	if authCode != "" {
		resp.Fields[DE38AuthCode] = authCode
	}
	return resp, nil
}

func responseMTI(req string) (string, error) {
	switch req {
	case MTIAuthorizationRequest:
		return MTIAuthorizationResponse, nil
	case MTIFinancialRequest:
		return MTIFinancialResponse, nil
	case MTIReversalRequest:
		return MTIReversalResponse, nil
	case MTIReconciliationRequest:
		return MTIReconciliationResponse, nil
	case MTINetworkMgmtRequest:
		return MTINetworkMgmtResponse, nil
	default:
		return "", fmt.Errorf("%w: %s", ErrBadMTI, req)
	}
}

// IsReversal reports whether this is a reversal (0400) — reversals must be
// auto-approved by the acquirer per ISO 8583 rules (never decline a reversal).
func (m *Message) IsReversal() bool { return m.MTI == MTIReversalRequest }
