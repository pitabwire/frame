package postgres_test

import (
	"encoding/binary"
	"io"
	"net"
	"net/url"
	"sync/atomic"
	"testing"
)

// rttProxy forwards TCP to a Postgres server and counts ReadyForQuery ('Z')
// messages from the server, each of which ends a client round trip (one Sync
// or simple Query), and CommandComplete ('C') messages, one per physical
// statement executed (bindings, BEGIN/COMMIT included).
type rttProxy struct {
	ln       net.Listener
	target   string
	ready    atomic.Int64 // ReadyForQuery: client round trips
	commands atomic.Int64 // CommandComplete: physical statements executed
}

func newRTTProxy(tb testing.TB, dsn string) (*rttProxy, string) {
	tb.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		tb.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	p := &rttProxy{ln: ln, target: u.Host}
	tb.Cleanup(func() { _ = ln.Close() })
	go p.serve()
	u.Host = ln.Addr().String()
	return p, u.String()
}

func (p *rttProxy) serve() {
	for {
		client, err := p.ln.Accept()
		if err != nil {
			return
		}
		server, err := net.Dial("tcp", p.target)
		if err != nil {
			_ = client.Close()
			continue
		}
		go func() { _, _ = io.Copy(server, client); _ = server.Close() }()
		go func() { p.countServer(client, server); _ = client.Close() }()
	}
}

// countServer copies server->client, parsing message framing. The first
// response byte may be the SSL negotiation answer ('N'), which is unframed.
//
//nolint:gocognit,nestif // linear protocol framing loop
func (p *rttProxy) countServer(client, server net.Conn) {
	header := make([]byte, 5)
	first := true
	for {
		if first {
			if _, err := io.ReadFull(server, header[:1]); err != nil {
				return
			}
			if header[0] == 'N' || header[0] == 'S' {
				if _, err := client.Write(header[:1]); err != nil {
					return
				}
				first = false
				continue
			}
			if _, err := io.ReadFull(server, header[1:]); err != nil {
				return
			}
		} else if _, err := io.ReadFull(server, header); err != nil {
			return
		}
		first = false
		switch header[0] {
		case 'Z':
			p.ready.Add(1)
		case 'C':
			p.commands.Add(1)
		}
		n := int64(binary.BigEndian.Uint32(header[1:])) - 4
		if _, err := client.Write(header); err != nil {
			return
		}
		if _, err := io.CopyN(client, server, n); err != nil {
			return
		}
	}
}
