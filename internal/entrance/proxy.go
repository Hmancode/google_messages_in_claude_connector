package entrance

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"sync"
	"time"
)

// proxyListener reads the PROXY protocol v2 header that Tailscale Funnel puts
// in front of each connection, so the caller's real address is known, and
// drops connections from anywhere else than the allowed ranges.
type proxyListener struct {
	net.Listener
	from []netip.Prefix
}

func (l *proxyListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &proxyConn{Conn: c, from: l.from}, nil
}

// proxyConn reads the header on first use, in the connection's own goroutine.
type proxyConn struct {
	net.Conn
	from []netip.Prefix
	once sync.Once
	addr net.Addr
	err  error
}

func (c *proxyConn) init() {
	c.once.Do(func() {
		_ = c.Conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		ap, err := readProxyHeader(c.Conn)
		_ = c.Conn.SetReadDeadline(time.Time{})
		if err == nil && !allowed(ap.Addr(), c.from) {
			err = errors.New("address not allowed")
		}
		if err != nil {
			c.err, c.addr = err, &net.TCPAddr{}
			_ = c.Conn.Close()
			return
		}
		c.addr = net.TCPAddrFromAddrPort(ap)
	})
}

func (c *proxyConn) RemoteAddr() net.Addr { c.init(); return c.addr }

func (c *proxyConn) Read(b []byte) (int, error) {
	c.init()
	if c.err != nil {
		return 0, c.err
	}
	return c.Conn.Read(b)
}

var proxySig = []byte("\r\n\r\n\x00\r\nQUIT\n")

func readProxyHeader(r io.Reader) (netip.AddrPort, error) {
	bad := errors.New("no valid PROXY header")
	h := make([]byte, 16)
	if _, err := io.ReadFull(r, h); err != nil {
		return netip.AddrPort{}, err
	}
	n := int(binary.BigEndian.Uint16(h[14:]))
	// Version 2, command PROXY. LOCAL (health checks) carries no address.
	if !bytes.Equal(h[:12], proxySig) || h[12] != 0x21 || n > 1024 {
		return netip.AddrPort{}, bad
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		return netip.AddrPort{}, err
	}
	switch {
	case h[13] == 0x11 && n >= 12: // TCP over IPv4
		return netip.AddrPortFrom(netip.AddrFrom4([4]byte(body[:4])), binary.BigEndian.Uint16(body[8:])), nil
	case h[13] == 0x21 && n >= 36: // TCP over IPv6
		return netip.AddrPortFrom(netip.AddrFrom16([16]byte(body[:16])).Unmap(), binary.BigEndian.Uint16(body[32:])), nil
	}
	return netip.AddrPort{}, bad
}

// limitListener caps open connections. Extra ones are closed.
type limitListener struct {
	net.Listener
	slots chan struct{}
}

func (l *limitListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		select {
		case l.slots <- struct{}{}:
			return &limitConn{Conn: c, free: sync.OnceFunc(func() { <-l.slots })}, nil
		default:
			_ = c.Close() // full: refuse instead of queueing
		}
	}
}

type limitConn struct {
	net.Conn
	free func()
}

func (c *limitConn) Close() error {
	err := c.Conn.Close()
	c.free()
	return err
}
