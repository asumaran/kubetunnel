package doctor

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"sort"
	"strings"
	"time"
)

// PublicLookup returns a lookup that asks the DNS server at addr
// (host:port) directly for A and AAAA records. It never reads the hosts
// file: Go's own resolver answers from /etc/hosts before any server, which
// would hide exactly what this lookup is for (where the name points
// without kubetunnel).
func PublicLookup(addr string) func(context.Context, string) ([]string, error) {
	return func(ctx context.Context, host string) ([]string, error) {
		ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
		defer cancel()
		var addrs []string
		var errs []error
		seen := map[string]bool{}
		for _, qtype := range []uint16{1, 28} { // A, AAAA
			got, err := queryDNS(ctx, addr, host, qtype)
			if err != nil {
				if !seen[err.Error()] {
					seen[err.Error()] = true
					errs = append(errs, err)
				}
				continue
			}
			addrs = append(addrs, got...)
		}
		if len(addrs) > 0 {
			sort.Strings(addrs)
			return addrs, nil
		}
		if len(errs) > 0 {
			return nil, fmt.Errorf("lookup %s on %s: %w", host, addr, errors.Join(errs...))
		}
		return nil, fmt.Errorf("lookup %s on %s: no such host", host, addr)
	}
}

var errNXDomain = errors.New("no such host")

func queryDNS(ctx context.Context, server, host string, qtype uint16) ([]string, error) {
	var idb [2]byte
	_, _ = rand.Read(idb[:])
	id := binary.BigEndian.Uint16(idb[:])
	q := make([]byte, 12, 512)
	binary.BigEndian.PutUint16(q[0:], id)
	binary.BigEndian.PutUint16(q[2:], 0x0100) // recursion desired
	binary.BigEndian.PutUint16(q[4:], 1)      // one question
	for _, label := range strings.Split(strings.TrimSuffix(host, "."), ".") {
		if len(label) == 0 || len(label) > 63 {
			return nil, fmt.Errorf("invalid name %q", host)
		}
		q = append(q, byte(len(label)))
		q = append(q, label...)
	}
	q = append(q, 0, byte(qtype>>8), byte(qtype), 0, 1) // QTYPE, class IN

	d := net.Dialer{}
	conn, err := d.DialContext(ctx, "udp", server)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	} else {
		_ = conn.SetDeadline(time.Now().Add(lookupTimeout))
	}
	if _, err := conn.Write(q); err != nil {
		return nil, err
	}
	buf := make([]byte, 4096)
	for {
		n, err := conn.Read(buf)
		if err != nil {
			return nil, err
		}
		if n < 12 || binary.BigEndian.Uint16(buf[0:]) != id {
			continue // not our answer
		}
		return parseAnswer(buf[:n], qtype)
	}
}

// parseAnswer extracts the addresses of type qtype from a DNS response.
func parseAnswer(msg []byte, qtype uint16) ([]string, error) {
	flags := binary.BigEndian.Uint16(msg[2:])
	switch rcode := flags & 0xF; rcode {
	case 0:
	case 3:
		return nil, errNXDomain
	default:
		return nil, fmt.Errorf("server answered rcode %d", rcode)
	}
	qd := int(binary.BigEndian.Uint16(msg[4:]))
	an := int(binary.BigEndian.Uint16(msg[6:]))
	off := 12
	var err error
	for i := 0; i < qd; i++ {
		if off, err = skipName(msg, off); err != nil {
			return nil, err
		}
		off += 4
	}
	var out []string
	for i := 0; i < an; i++ {
		if off, err = skipName(msg, off); err != nil {
			return nil, err
		}
		if off+10 > len(msg) {
			return nil, errors.New("short answer")
		}
		typ := binary.BigEndian.Uint16(msg[off:])
		rdlen := int(binary.BigEndian.Uint16(msg[off+8:]))
		off += 10
		if off+rdlen > len(msg) {
			return nil, errors.New("short answer")
		}
		if typ == qtype && (rdlen == 4 || rdlen == 16) {
			out = append(out, net.IP(msg[off:off+rdlen]).String())
		}
		off += rdlen
	}
	return out, nil
}

func skipName(msg []byte, off int) (int, error) {
	for {
		if off >= len(msg) {
			return 0, errors.New("short name")
		}
		l := int(msg[off])
		switch {
		case l == 0:
			return off + 1, nil
		case l&0xC0 == 0xC0: // compression pointer
			return off + 2, nil
		default:
			off += 1 + l
		}
	}
}
