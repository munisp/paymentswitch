// TCP server terminating ISO 8583 acquirer connections and bridging into the
// Fluvio pipeline. Reversals (0400) are auto-approved per ISO rules; network
// management (0800 echo/sign-on) is answered locally; financial requests are
// published to Fluvio and the response waits on the correlation topic keyed
// by RRN+STAN (the real reconciliation keys).
package iso8583

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// Processor handles a canonical transaction and returns the ISO response code
// + optional auth code. Wired to the Fluvio producer + Temporal workflow.
type Processor interface {
	Process(ctx context.Context, tx *CanonicalTransaction) (respCode, authCode string, err error)
}

// Reconciler is an optional Processor extension handling 0500 reconciliation
// (batch totals) requests. If the processor does not implement it, the server
// falls back to accept-all reconciliation.
type Reconciler interface {
	Reconcile(ctx context.Context, tx CanonicalTransaction) error
}

// duplicateSTANs counts retransmitted requests (same STAN on one connection).
// LIMITATION: detection is per-connection only — a retry over a NEW connection
// is not recognized as a duplicate (would need a shared STAN registry keyed
// by terminal+STAN with the original response cached for exact replay).
var duplicateSTANs atomic.Uint64

// DuplicateSTANCount exposes the duplicate-retransmission counter for metrics.
func DuplicateSTANCount() uint64 { return duplicateSTANs.Load() }

type Server struct {
	addr      string
	processor Processor
	timeout   time.Duration
	mu        sync.Mutex
	listener  net.Listener
	conns     map[net.Conn]struct{}
}

func NewServer(addr string, p Processor) *Server {
	return &Server{addr: addr, processor: p, timeout: 30 * time.Second,
		conns: make(map[net.Conn]struct{})}
}

func (s *Server) ListenAndServe(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.addr)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.listener = ln
	s.mu.Unlock()
	defer ln.Close()

	go func() { <-ctx.Done(); ln.Close() }()

	for {
		conn, err := ln.Accept()
		if err != nil {
			select {
			case <-ctx.Done():
				return nil
			default:
				return fmt.Errorf("accept: %w", err)
			}
		}
		s.mu.Lock()
		s.conns[conn] = struct{}{}
		s.mu.Unlock()
		go s.handleConn(ctx, conn)
	}
}

func (s *Server) handleConn(ctx context.Context, conn net.Conn) {
	defer func() {
		s.mu.Lock()
		delete(s.conns, conn)
		s.mu.Unlock()
		conn.Close()
	}()

	seenSTANs := make(map[string]struct{}) // per-remote duplicate-STAN registry
	for {
		conn.SetReadDeadline(time.Now().Add(s.timeout))
		hdr := make([]byte, 2)
		if _, err := io.ReadFull(conn, hdr); err != nil {
			return // timeout or close
		}
		n := int(hdr[0])<<8 | int(hdr[1])
		if n <= 0 || n > 8192 {
			return // implausible length — drop connection
		}
		body := make([]byte, n)
		if _, err := io.ReadFull(conn, body); err != nil {
			return
		}

		msg, err := Unpack(body)
		if err != nil {
			return // malformed ISO message — drop
		}

		resp, rerr := s.dispatch(ctx, msg, seenSTANs, conn.RemoteAddr().String())
		if rerr != nil {
			// build a decline response so the terminal isn't orphaned
			resp, _ = msg.BuildResponse(RCSystemMalfunction, "")
			if resp == nil {
				return
			}
		}
		packed, err := resp.Pack()
		if err != nil {
			return
		}
		conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
		if _, err := conn.Write(WriteFrame(packed)); err != nil {
			return
		}
	}
}

// markSTAN records a STAN for this connection, reporting true if it is a
// retransmission (same STAN seen before on this remote).
func markSTAN(seen map[string]struct{}, stan string) bool {
	if stan == "" {
		return false
	}
	if _, dup := seen[stan]; dup {
		return true
	}
	seen[stan] = struct{}{}
	return false
}

func (s *Server) dispatch(ctx context.Context, msg *Message, seenSTANs map[string]struct{}, remote string) (*Message, error) {
	switch msg.MTI {
	case MTINetworkMgmtRequest:
		// sign-on/echo — answer locally, no pipeline involvement
		return msg.BuildResponse(RCApproved, "")

	case MTIReconciliationRequest:
		// 0500 reconciliation: echo the recon keys in a 0510. The Reconciler
		// hook validates batch totals; absent a hook we accept-all (placeholder
		// until the settlement batch service is wired).
		resp, err := msg.BuildResponse(RCApproved, "")
		if err != nil {
			return nil, err
		}
		if tx, cerr := msg.ToCanonical(); cerr == nil {
			if rec, ok := s.processor.(Reconciler); ok {
				if rerr := rec.Reconcile(ctx, *tx); rerr != nil {
					return msg.BuildResponse(RCSystemMalfunction, "")
				}
			}
		}
		return resp, nil

	case MTIReversalRequest:
		// ISO 8583 rule: acquirer NEVER declines a reversal
		tx, err := msg.ToCanonical()
		if err != nil {
			return msg.BuildResponse(RCApproved, "") // approve regardless
		}
		if s.processor != nil {
			// best-effort: publish the reversal, always approve to terminal
			_, _, _ = s.processor.Process(ctx, tx)
		}
		return msg.BuildResponse(RCApproved, "")

	case MTIAuthorizationRequest, MTIFinancialRequest:
		tx, err := msg.ToCanonical()
		if err != nil {
			return msg.BuildResponse(RCSystemMalfunction, "")
		}
		// duplicate-STAN detection (terminal retransmission after a timeout):
		// we still process and respond with the normal outcome, but log and
		// count it. Exact response replay requires a cross-connection response
		// cache — see limitation note on duplicateSTANs.
		if markSTAN(seenSTANs, tx.STAN) {
			duplicateSTANs.Add(1)
			log.Printf("iso8583: duplicate STAN %s from %s (RRN %s) — retransmission", tx.STAN, remote, tx.RRN)
		}
		if s.processor == nil {
			return msg.BuildResponse(RCSystemMalfunction, "")
		}
		code, auth, err := s.processor.Process(ctx, tx)
		if err != nil {
			return msg.BuildResponse(RCSystemMalfunction, "")
		}
		return msg.BuildResponse(code, auth)

	default:
		return nil, fmt.Errorf("%w: %s", ErrBadMTI, msg.MTI)
	}
}
