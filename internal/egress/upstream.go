package egress

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/creekxi2026/ci-runner/internal/egressdiag"
)

const (
	upstreamHandshakeTimeout = 15 * time.Second
	upstreamMaxHeaderBytes   = 32768
)

// bufferedConn wraps a net.Conn so bytes already read into a bufio.Reader
// during HTTP header parsing are drained before reading from the socket.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) {
	if c.r != nil && c.r.Buffered() > 0 {
		return c.r.Read(p)
	}
	return c.Conn.Read(p)
}

func (c *bufferedConn) CloseWrite() error { return closeWrite(c.Conn) }

func validateUpstreamURL(value string) (string, error) {
	u, err := url.Parse(value)
	if err != nil ||
		u.Scheme != "http" ||
		u.Hostname() == "" ||
		u.User != nil ||
		u.RawQuery != "" ||
		u.ForceQuery ||
		u.Fragment != "" ||
		(u.Path != "" && u.Path != "/") ||
		strings.TrimSpace(value) != value {
		return "", newCodedError(egressdiag.ErrValue, "invalid trusted upstream", nil)
	}
	port := u.Port()
	if port == "" {
		port = "80"
	} else if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return "", newCodedError(egressdiag.ErrValue, "invalid trusted upstream port", err)
	}
	return net.JoinHostPort(u.Hostname(), port), nil
}

// dialUpstreamTunnel performs the complete upstream CONNECT handshake over a dialed conn,
// returning a bufferedConn that preserves any payload bytes sent immediately after \r\n\r\n.
func (p *Proxy) dialUpstreamTunnel(ctx context.Context, addr netip.Addr, port int, upstreamValue string) (net.Conn, error) {
	proxyAddr, err := validateUpstreamURL(upstreamValue)
	if err != nil {
		return nil, err
	}
	deadline := p.now().Add(durationOr(p.UpstreamTimeout, upstreamHandshakeTimeout))
	dialCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	conn, err := p.dialer()(dialCtx, "tcp", proxyAddr)
	if err != nil {
		return nil, classifyTransportError(err)
	}
	wrapped, err := p.handshakeUpstream(conn, addr, port, deadline)
	if err != nil {
		conn.Close()
		return nil, err
	}
	return wrapped, nil
}

func (p *Proxy) handshakeUpstream(conn net.Conn, addr netip.Addr, port int, deadline time.Time) (net.Conn, error) {
	if !p.now().Before(deadline) {
		return nil, newCodedError(egressdiag.ErrTimeout, "upstream handshake deadline exceeded", context.DeadlineExceeded)
	}
	_ = conn.SetDeadline(deadline)

	authority := net.JoinHostPort(addr.String(), strconv.Itoa(port))
	if _, err := io.WriteString(conn, "CONNECT "+authority+" HTTP/1.1\r\nHost: "+authority+"\r\n\r\n"); err != nil {
		return nil, classifyTransportError(err)
	}

	br := bufio.NewReaderSize(conn, 4096)
	var statusLine string
	total := 0
	for {
		if !p.now().Before(deadline) {
			return nil, newCodedError(egressdiag.ErrTimeout, "upstream handshake deadline exceeded", context.DeadlineExceeded)
		}
		line, err := readCRLFLine(br, upstreamMaxHeaderBytes-total, egressdiag.ErrUpstreamHTTP)
		if err != nil {
			return nil, err
		}
		total += len(line)
		if statusLine == "" {
			statusLine = line
		}
		if line == "\r\n" {
			break
		}
	}
	if !p.now().Before(deadline) {
		return nil, newCodedError(egressdiag.ErrTimeout, "upstream handshake deadline exceeded", context.DeadlineExceeded)
	}

	fields := strings.Fields(strings.TrimSuffix(statusLine, "\r\n"))
	if len(fields) < 2 || (fields[0] != "HTTP/1.0" && fields[0] != "HTTP/1.1") || fields[1] != "200" {
		return nil, newCodedError(egressdiag.ErrUpstreamHTTP, fmt.Sprintf("upstream refused connection: %q", strings.Join(fields, " ")), nil)
	}

	_ = conn.SetDeadline(time.Time{})
	if br.Buffered() > 0 {
		return &bufferedConn{Conn: conn, r: br}, nil
	}
	return conn, nil
}
