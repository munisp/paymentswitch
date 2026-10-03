package iso8583

import (
	"context"
	"net"
	"testing"
	"time"
)

type stubProcessor struct {
	lastTx *CanonicalTransaction
}

func (p *stubProcessor) Process(ctx context.Context, tx *CanonicalTransaction) (string, string, error) {
	p.lastTx = tx
	return RCApproved, "A1B2C3", nil
}

func dialAndExchange(t *testing.T, addr string, msg *Message) *Message {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	packed, _ := msg.Pack()
	conn.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := conn.Write(WriteFrame(packed)); err != nil {
		t.Fatalf("write: %v", err)
	}
	hdr := make([]byte, 2)
	if _, err := conn.Read(hdr); err != nil {
		t.Fatalf("read hdr: %v", err)
	}
	n := int(hdr[0])<<8 | int(hdr[1])
	body := make([]byte, n)
	if _, err := conn.Read(body); err != nil {
		t.Fatalf("read body: %v", err)
	}
	resp, err := Unpack(body)
	if err != nil {
		t.Fatalf("unpack resp: %v", err)
	}
	return resp
}

func TestServerFinancialRequest(t *testing.T) {
	proc := &stubProcessor{}
	srv := NewServer("127.0.0.1:0", proc)
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	srv.addr = ln.Addr().String()
	ln.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go srv.ListenAndServe(ctx)
	time.Sleep(100 * time.Millisecond)

	resp := dialAndExchange(t, srv.addr, buildRequest(t))
	if resp.MTI != MTIFinancialResponse {
		t.Errorf("resp MTI %q", resp.MTI)
	}
	if resp.Fields[DE39ResponseCode] != RCApproved {
		t.Errorf("resp code %q", resp.Fields[DE39ResponseCode])
	}
	if resp.Fields[DE38AuthCode] != "A1B2C3" {
		t.Errorf("auth code %q", resp.Fields[DE38AuthCode])
	}
	if proc.lastTx == nil || proc.lastTx.RRN != "526812345678" {
		t.Errorf("processor didn't get canonical tx with RRN")
	}
	if proc.lastTx != nil && proc.lastTx.AmountKobo != 150000 {
		t.Errorf("amount %d", proc.lastTx.AmountKobo)
	}
}

func TestServerReversalAutoApproved(t *testing.T) {
	proc := &stubProcessor{}
	srv := NewServer("127.0.0.1:0", proc)
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	srv.addr = ln.Addr().String()
	ln.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go srv.ListenAndServe(ctx)
	time.Sleep(100 * time.Millisecond)

	rev := buildRequest(t)
	rev.MTI = MTIReversalRequest
	resp := dialAndExchange(t, srv.addr, rev)
	if resp.Fields[DE39ResponseCode] != RCApproved {
		t.Errorf("reversal must auto-approve, got %q", resp.Fields[DE39ResponseCode])
	}
}

func TestServerNetworkMgmt(t *testing.T) {
	srv := NewServer("127.0.0.1:0", nil) // no processor needed
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	srv.addr = ln.Addr().String()
	ln.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go srv.ListenAndServe(ctx)
	time.Sleep(100 * time.Millisecond)

	nm := &Message{MTI: MTINetworkMgmtRequest, Fields: map[int]string{
		DE7TransmissionDT: "0925080300", DE11STAN: "000001", DE24NII: "001",
	}}
	resp := dialAndExchange(t, srv.addr, nm)
	if resp.MTI != MTINetworkMgmtResponse {
		t.Errorf("nm resp MTI %q", resp.MTI)
	}
	if resp.Fields[DE39ResponseCode] != RCApproved {
		t.Errorf("sign-on declined: %q", resp.Fields[DE39ResponseCode])
	}
}
