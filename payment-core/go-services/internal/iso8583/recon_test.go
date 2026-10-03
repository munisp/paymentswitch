package iso8583

import (
	"context"
	"io"
	"net"
	"testing"
	"time"
)

type reconProcessor struct {
	stubProcessor
	reconciled *CanonicalTransaction
	reconErr   error
}

func (p *reconProcessor) Reconcile(ctx context.Context, tx CanonicalTransaction) error {
	p.reconciled = &tx
	return p.reconErr
}

func startServer(t *testing.T, p Processor) (*Server, context.CancelFunc) {
	t.Helper()
	srv := NewServer("127.0.0.1:0", p)
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	srv.addr = ln.Addr().String()
	ln.Close()
	ctx, cancel := context.WithCancel(context.Background())
	go srv.ListenAndServe(ctx)
	time.Sleep(100 * time.Millisecond)
	return srv, cancel
}

func TestServerReconciliationAccepted(t *testing.T) {
	proc := &reconProcessor{}
	srv, cancel := startServer(t, proc)
	defer cancel()

	recon := buildRequest(t)
	recon.MTI = MTIReconciliationRequest
	resp := dialAndExchange(t, srv.addr, recon)
	if resp.MTI != MTIReconciliationResponse {
		t.Fatalf("resp MTI %q, want 0510", resp.MTI)
	}
	if resp.Fields[DE39ResponseCode] != RCApproved {
		t.Errorf("recon resp code %q", resp.Fields[DE39ResponseCode])
	}
	// recon keys echoed
	if resp.Fields[DE11STAN] != "123456" || resp.Fields[DE37RRN] != "526812345678" ||
		resp.Fields[DE41TerminalID] != "2NGP0001" {
		t.Errorf("recon keys not echoed: %+v", resp.Fields)
	}
	if proc.reconciled == nil || proc.reconciled.STAN != "123456" {
		t.Errorf("Reconcile hook not invoked with canonical tx")
	}
}

func TestServerReconciliationAcceptAllWithoutHook(t *testing.T) {
	srv, cancel := startServer(t, &stubProcessor{}) // no Reconciler
	defer cancel()
	recon := buildRequest(t)
	recon.MTI = MTIReconciliationRequest
	resp := dialAndExchange(t, srv.addr, recon)
	if resp.MTI != MTIReconciliationResponse || resp.Fields[DE39ResponseCode] != RCApproved {
		t.Errorf("accept-all recon failed: MTI %q code %q", resp.MTI, resp.Fields[DE39ResponseCode])
	}
}

func TestServerDuplicateSTANDetected(t *testing.T) {
	proc := &stubProcessor{}
	srv, cancel := startServer(t, proc)
	defer cancel()

	before := DuplicateSTANCount()
	conn, err := net.DialTimeout("tcp", srv.addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))

	packed, _ := buildRequest(t).Pack()
	frame := WriteFrame(packed)
	for i := 0; i < 2; i++ { // same STAN twice on one connection
		if _, err := conn.Write(frame); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
		hdr := make([]byte, 2)
		if _, err := io.ReadFull(conn, hdr); err != nil {
			t.Fatalf("read hdr %d: %v", i, err)
		}
		body := make([]byte, int(hdr[0])<<8|int(hdr[1]))
		if _, err := io.ReadFull(conn, body); err != nil {
			t.Fatalf("read body %d: %v", i, err)
		}
		resp, err := Unpack(body)
		if err != nil {
			t.Fatalf("unpack %d: %v", i, err)
		}
		if resp.Fields[DE39ResponseCode] != RCApproved {
			t.Errorf("resp %d code %q, want approval (duplicate still answered)", i, resp.Fields[DE39ResponseCode])
		}
	}
	if got := DuplicateSTANCount(); got != before+1 {
		t.Errorf("duplicate counter = %d, want %d", got, before+1)
	}
}
