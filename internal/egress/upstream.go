package egress

import (
	"bufio"
	"bytes"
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

func (c *bufferedConn) CloseWrite() error {
	return closeWrite(c.Conn)
}

func validateUpstreamURL(value string) (*url.URL, string, error) {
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
		return nil, "", newCodedError(egressdiag.ErrValue, "invalid trusted upstream", nil)
	}
	port := u.Port()
	if port == "" {
		port = "80"
	} else {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return nil, "", newCodedError(egressdiag.ErrValue, "invalid trusted upstream port", err)
		}
	}
	return u, net.JoinHostPort(u.Hostname(), port), nil
}

// dialUpstreamTunnel performs the complete upstream CONNECT handshake over a dialed conn,
// returning a bufferedConn that preserves any payload bytes sent immediately after \r\n\r\n.
func (p *Proxy) dialUpstreamTunnel(ctx context.Context, addr netip.Addr, port int, upstreamValue string) (net.Conn, error) {
	_, proxyAddr, err := validateUpstreamURL(upstreamValue)
	if err != nil {
		return nil, err
	}
	deadline := p.now().Add(p.upstreamTimeout())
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
	req := "CONNECT " + authority + " HTTP/1.1\r\nHost: " + authority + "\r\n\r\n"
	if _, err := io.WriteString(conn, req); err != nil {
		return nil, classifyTransportError(err)
	}

	br := bufio.NewReaderSize(conn, 4096)
	var statusLine []byte
	total := 0
	for {
		if !p.now().Before(deadline) {
			return nil, newCodedError(egressdiag.ErrTimeout, "upstream handshake deadline exceeded", context.DeadlineExceeded)
		}
		line, err := readCRLFLine(br, upstreamMaxHeaderBytes-total)
		if err != nil {
			return nil, err
		}
		total += len(line)
		if total > upstreamMaxHeaderBytes {
			return nil, newCodedError(egressdiag.ErrUpstreamHTTP, "upstream response header too large", nil)
		}
		if statusLine == nil {
			statusLine = line
		}
		if bytes.Equal(line, []byte("\r\n")) {
			break
		}
	}
	if !p.now().Before(deadline) {
		return nil, newCodedError(egressdiag.ErrTimeout, "upstream handshake deadline exceeded", context.DeadlineExceeded)
	}

	fields := strings.Fields(strings.TrimSuffix(string(statusLine), "\r\n"))
	if len(fields) < 2 || (fields[0] != "HTTP/1.0" && fields[0] != "HTTP/1.1") || fields[1] != "200" {
		return nil, newCodedError(egressdiag.ErrUpstreamHTTP, fmt.Sprintf("upstream refused connection: %q", strings.Join(fields, " ")), nil)
	}

	_ = conn.SetDeadline(time.Time{})
	if br.Buffered() > 0 {
		return &bufferedConn{Conn: conn, r: br}, nil
	}
	return conn, nil
}

// readCRLFLine reads a single line ending in \r\n bounded by maxBytes.
func readCRLFLine(r *bufio.Reader, maxBytes int) ([]byte, error) {
	if maxBytes <= 0 {
		return nil, newCodedError(egressdiag.ErrUpstreamHTTP, "header size limit exceeded", nil)
	}
	var out []byte
	for {
		slice, err := r.ReadSlice('\n')
		if len(slice) > 0 {
			if len(out)+len(slice) > maxBytes {
				return nil, newCodedError(egressdiag.ErrUpstreamHTTP, "header size limit exceeded", nil)
			}
			out = append(out, slice...)
		}
		if err == nil {
			if !bytes.HasSuffix(out, []byte("\r\n")) {
				return nil, newCodedError(egressdiag.ErrUpstreamHTTP, "invalid CRLF line ending", nil)
			}
			return out, nil
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err == io.EOF {
			return nil, newCodedError(egressdiag.ErrEOF, "unexpected EOF in upstream response", err)
		}
		return nil, classifyTransportError(err)
	}
}
