package doctor

import (
	"context"
	"encoding/binary"
	"net"
	"strings"
	"sync/atomic"
	"testing"
)

// fakeDNS answers every A query with 203.0.113.7 and every AAAA query with
// nothing, and counts the queries it saw.
func fakeDNS(t *testing.T, rcode byte) (string, *atomic.Int32) {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	n := new(atomic.Int32)
	go func() {
		buf := make([]byte, 512)
		for {
			m, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			n.Add(1)
			q := append([]byte{}, buf[:m]...)
			qtype := binary.BigEndian.Uint16(q[m-4:])
			resp := append([]byte{}, q...)
			resp[2] |= 0x80 // response
			resp[3] = rcode
			if qtype == 1 && rcode == 0 {
				binary.BigEndian.PutUint16(resp[6:], 1)
				resp = append(resp, 0xC0, 12, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4, 203, 0, 113, 7)
			}
			pc.WriteTo(resp, from)
		}
	}()
	return pc.LocalAddr().String(), n
}

func TestPublicLookupAsksTheServer(t *testing.T) {
	addr, n := fakeDNS(t, 0)
	// localhost is in every hosts file: a lookup that read it would never
	// reach the server.
	got, err := PublicLookup(addr)(context.Background(), "localhost")
	if err != nil || len(got) != 1 || got[0] != "203.0.113.7" || n.Load() != 2 {
		t.Fatalf("got %v, %v after %d queries", got, err, n.Load())
	}
}

func TestPublicLookupNXDomain(t *testing.T) {
	addr, _ := fakeDNS(t, 3)
	_, err := PublicLookup(addr)(context.Background(), "nothing.example.test")
	if err == nil || !strings.Contains(err.Error(), "no such host") || !strings.Contains(err.Error(), addr) {
		t.Fatalf("err = %v", err)
	}
}
