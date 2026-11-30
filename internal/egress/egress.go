package egress

import (
	"bufio"
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creekxi2026/ci-runner/internal/egressdiag"
)

const (
	DefaultListenAddr    = "0.0.0.0:3128"
	RelayIdleSeconds     = 300
	requestReadTimeout   = 20 * time.Second
	dialTimeout          = 15 * time.Second
	maxRequestLineBytes  = 8192
	maxRequestHeaderSize = 32768
)

type codedError struct {
	code string
	msg  string
	err  error
}

func newCodedError(code, msg string, err error) error {
	return &codedError{code: code, msg: msg, err: err}
}

func (e *codedError) Error() string {
	if e.err != nil {
		return e.msg + ": " + e.err.Error()
	}
	return e.msg
}

func (e *codedError) Unwrap() error { return e.err }

// ClassifyError maps any Go error to an allowlisted egressdiag error_type string.
func ClassifyError(err error) string {
	if err == nil {
		return ""
	}
	var ce *codedError
	if errors.As(err, &ce) && egressdiag.ValidErrorType(ce.code) && ce.code != "" {
		return ce.code
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return egressdiag.ErrTimeout
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return egressdiag.ErrTimeout
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		if dnsErr.IsTimeout {
			return egressdiag.ErrTimeout
		}
		return egressdiag.ErrDNS
	}
	var x509Unknown x509.UnknownAuthorityError
	var x509Host x509.HostnameError
	var x509Invalid x509.CertificateInvalidError
	if errors.As(err, &x509Unknown) || errors.As(err, &x509Host) || errors.As(err, &x509Invalid) {
		return egressdiag.ErrTLS
	}
	if errors.Is(err, syscall.ECONNRESET) {
		return egressdiag.ErrConnectionReset
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return egressdiag.ErrConnectionRefused
	}
	if errors.Is(err, syscall.EPIPE) {
		return egressdiag.ErrBrokenPipe
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return egressdiag.ErrEOF
	}
	return egressdiag.ErrOS
}

func classifyTransportError(err error) error {
	if err == nil {
		return nil
	}
	var ce *codedError
	if errors.As(err, &ce) {
		return err
	}
	return newCodedError(ClassifyError(err), "transport error", err)
}

func isTimeoutError(err error) bool {
	return ClassifyError(err) == egressdiag.ErrTimeout
}

// Proxy implements a public-only HTTP/CONNECT proxy that resolves once,
// validates all DNS answers as public IPs, dials the pinned numeric IP,
// and emits sanitized JSON close diagnostics to LogOutput.
type Proxy struct {
	DoHURL          string
	UpstreamProxy   string
	IdleTimeout     time.Duration
	DialTimeout     time.Duration
	UpstreamTimeout time.Duration
	LogOutput       io.Writer

	// Optional seams for deterministic unit testing.
	dohClient   *http.Client
	lookupNetIP func(ctx context.Context, host string) ([]netip.Addr, error)
	dialContext func(ctx context.Context, network, address string) (net.Conn, error)
	connectFn   func(ctx context.Context, host string, port int, diag *egressdiag.CloseRecord) (net.Conn, error)
	clock       func() time.Time

	logMu sync.Mutex
}

// NewFromEnv constructs a Proxy configured from PUBLIC_EGRESS_DOH_URL and PUBLIC_EGRESS_UPSTREAM_PROXY.
func NewFromEnv() *Proxy {
	return &Proxy{
		DoHURL:        os.Getenv("PUBLIC_EGRESS_DOH_URL"),
		UpstreamProxy: os.Getenv("PUBLIC_EGRESS_UPSTREAM_PROXY"),
		IdleTimeout:   RelayIdleSeconds * time.Second,
		DialTimeout:   dialTimeout,
		LogOutput:     os.Stderr,
		dohClient:     newDoHClient(),
	}
}

func (p *Proxy) now() time.Time {
	if p.clock != nil {
		return p.clock()
	}
	return time.Now()
}

func (p *Proxy) relayIdleTimeout() time.Duration {
	if p.IdleTimeout > 0 {
		return p.IdleTimeout
	}
	return RelayIdleSeconds * time.Second
}

func (p *Proxy) dialBudget() time.Duration {
	if p.DialTimeout > 0 {
		return p.DialTimeout
	}
	return dialTimeout
}

func (p *Proxy) upstreamTimeout() time.Duration {
	if p.UpstreamTimeout > 0 {
		return p.UpstreamTimeout
	}
	return upstreamHandshakeTimeout
}

func (p *Proxy) dialer() func(ctx context.Context, network, address string) (net.Conn, error) {
	if p.dialContext != nil {
		return p.dialContext
	}
	d := &net.Dialer{Timeout: p.dialBudget()}
	return d.DialContext
}

// Resolve resolves host using DoH if configured, otherwise system DNS.
func (p *Proxy) Resolve(ctx context.Context, host string) ([]netip.Addr, error) {
	if p.DoHURL != "" {
		return p.resolveDoH(ctx, p.DoHURL, host)
	}
	if p.lookupNetIP != nil {
		return p.lookupNetIP(ctx, host)
	}
	if literal, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{literal}, nil
	}
	addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, classifyTransportError(err)
	}
	return addrs, nil
}

// Connect enforces port and public-IP policy, resolves once, and dials the pinned IP
// (directly or via the trusted upstream CONNECT proxy).
func (p *Proxy) Connect(ctx context.Context, host string, port int, diag *egressdiag.CloseRecord) (net.Conn, error) {
	if p.connectFn != nil {
		return p.connectFn(ctx, host, port, diag)
	}
	if diag == nil {
		diag = &egressdiag.CloseRecord{}
	}
	diag.Phase = egressdiag.PhasePolicy
	if port != 80 && port != 443 {
		return nil, newCodedError(egressdiag.ErrPolicy, "port denied", nil)
	}
	diag.Phase = egressdiag.PhaseResolve
	addrs, err := p.Resolve(ctx, host)
	if err != nil {
		return nil, err
	}
	if len(addrs) == 0 {
		return nil, newCodedError(egressdiag.ErrDNS, "DNS returned no addresses", nil)
	}
	diag.Phase = egressdiag.PhasePolicy
	for _, addr := range addrs {
		if !IsPublicAddr(addr) {
			return nil, newCodedError(egressdiag.ErrPolicy, "destination denied", nil)
		}
	}

	var lastErr error
	for _, rawAddr := range addrs {
		addr := rawAddr.Unmap()
		ipStr := addr.String()
		diag.PeerIP = &ipStr
		if p.UpstreamProxy != "" {
			diag.Phase = egressdiag.PhaseUpstreamHandshake
			conn, err := p.dialUpstreamTunnel(ctx, addr, port, p.UpstreamProxy)
			if err == nil {
				return conn, nil
			}
			lastErr = err
			// Invalid upstream URL is a permanent config error; don't retry per address.
			if ClassifyError(err) == egressdiag.ErrValue {
				return nil, err
			}
			continue
		}
		diag.Phase = egressdiag.PhaseDial
		dialCtx, cancel := context.WithTimeout(ctx, p.dialBudget())
		conn, err := p.dialer()(dialCtx, "tcp", net.JoinHostPort(ipStr, strconv.Itoa(port)))
		cancel()
		if err == nil {
			return conn, nil
		}
		lastErr = classifyTransportError(err)
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, newCodedError(egressdiag.ErrOS, "connection failed", nil)
}

// Serve accepts connections on ln until ln is closed.
func (p *Proxy) Serve(ln net.Listener) error {
	for {
		conn, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Temporary() {
				time.Sleep(10 * time.Millisecond)
				continue
			}
			return err
		}
		go p.HandleConn(conn)
	}
}

// ListenAndServe listens on addr (default 0.0.0.0:3128) and serves proxy requests.
func (p *Proxy) ListenAndServe(addr string) error {
	if addr == "" {
		addr = DefaultListenAddr
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	defer ln.Close()
	return p.Serve(ln)
}

func (p *Proxy) emitDiagnostic(rec egressdiag.CloseRecord) {
	out := p.LogOutput
	if out == nil {
		out = os.Stderr
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return
	}
	data = append(data, '\n')
	p.logMu.Lock()
	defer p.logMu.Unlock()
	_, _ = out.Write(data)
}

// HandleConn handles a single client proxy connection and emits one egress_close record.
func (p *Proxy) HandleConn(conn net.Conn) {
	defer conn.Close()

	started := p.now()
	lastIO := started
	responseStarted := false
	diag := egressdiag.CloseRecord{
		Event:          egressdiag.EventClose,
		Phase:          egressdiag.PhaseRequest,
		CloseReason:    egressdiag.ReasonEOF,
		CloseDirection: egressdiag.DirBoth,
		EOFDirections:  []string{},
	}

	var remote net.Conn
	defer func() {
		if remote != nil {
			_ = remote.Close()
		}
		dur := p.now().Sub(started).Seconds()
		if dur < 0 {
			dur = 0
		}
		lio := lastIO.Sub(started).Seconds()
		if lio < 0 {
			lio = 0
		}
		if lio > dur {
			lio = dur
		}
		diag.DurationSeconds = math.Round(dur*1e6) / 1e6
		diag.LastIOSeconds = math.Round(lio*1e6) / 1e6
		p.emitDiagnostic(diag)
	}()

	fail := func(err error, httpStatus string) {
		et := ClassifyError(err)
		diag.ErrorType = &et
		diag.CloseReason = egressdiag.ReasonError
		if responseStarted {
			return
		}
		if httpStatus == "" {
			switch {
			case isTimeoutError(err):
				httpStatus = "504 Gateway Timeout"
			case et == egressdiag.ErrPolicy:
				httpStatus = "403 Forbidden"
			case diag.Phase == egressdiag.PhaseRequest:
				httpStatus = "400 Bad Request"
			case diag.Phase == egressdiag.PhaseResolve || diag.Phase == egressdiag.PhaseDial || diag.Phase == egressdiag.PhaseUpstreamHandshake:
				httpStatus = "502 Bad Gateway"
			case et == egressdiag.ErrValue:
				httpStatus = "403 Forbidden"
			default:
				httpStatus = "502 Bad Gateway"
			}
		}
		_ = conn.SetWriteDeadline(p.now().Add(5 * time.Second))
		_, _ = io.WriteString(conn, "HTTP/1.1 "+httpStatus+"\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
	}

	_ = conn.SetReadDeadline(p.now().Add(requestReadTimeout))
	br := bufio.NewReaderSize(conn, 8192)
	reqLine, err := readRequestLine(br, maxRequestLineBytes)
	if err != nil {
		fail(err, "")
		return
	}
	method, target, version, err := parseRequestLine(reqLine)
	if err != nil {
		fail(err, "400 Bad Request")
		return
	}

	headers, err := readRequestHeaders(br, maxRequestHeaderSize)
	if err != nil {
		fail(err, "400 Bad Request")
		return
	}
	_ = conn.SetReadDeadline(time.Time{})

	var (
		host      string
		port      int
		plainPath string
	)
	if method == "CONNECT" {
		host, port, err = parseConnectTarget(target)
		if err != nil {
			fail(err, "400 Bad Request")
			return
		}
	} else {
		var u *url.URL
		u, host, port, err = parseHTTPTarget(target)
		if err != nil {
			fail(err, "")
			return
		}
		plainPath = u.EscapedPath()
		if plainPath == "" {
			plainPath = "/"
		}
		if u.RawQuery != "" {
			plainPath += "?" + u.RawQuery
		}
	}

	// Only ASCII DNS-label syntax (never raw authority/URL) enters diagnostics.
	if egressdiag.ValidHostname(host) {
		h := host
		diag.Hostname = &h
	}
	portCopy := port
	diag.Port = &portCopy
	diag.Phase = egressdiag.PhasePolicy

	remote, err = p.Connect(context.Background(), host, port, &diag)
	if err != nil {
		fail(err, "")
		return
	}

	diag.Phase = egressdiag.PhaseResponse
	if method == "CONNECT" {
		responseStarted = true
		_ = conn.SetWriteDeadline(p.now().Add(15 * time.Second))
		if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			fail(classifyTransportError(err), "")
			return
		}
		_ = conn.SetWriteDeadline(time.Time{})
	} else {
		var out bytes.Buffer
		out.WriteString(method + " " + plainPath + " " + version + "\r\n")
		for _, hdr := range headers {
			lower := strings.ToLower(hdr)
			if strings.HasPrefix(lower, "proxy-") || strings.HasPrefix(lower, "connection:") {
				continue
			}
			out.WriteString(hdr)
		}
		out.WriteString("Connection: close\r\n\r\n")
		_ = remote.SetWriteDeadline(p.now().Add(15 * time.Second))
		if err := writeFull(remote, out.Bytes()); err != nil {
			fail(classifyTransportError(err), "")
			return
		}
		_ = remote.SetWriteDeadline(time.Time{})
	}

	var clientConn net.Conn = conn
	if br.Buffered() > 0 {
		clientConn = &bufferedConn{Conn: conn, r: br}
	}

	diag.Phase = egressdiag.PhaseRelay
	res := p.relay(clientConn, remote, responseStarted)
	responseStarted = res.responseStarted
	lastIO = res.lastIO
	diag.BytesClientToServer = res.bytesClientToServer
	diag.BytesServerToClient = res.bytesServerToClient
	diag.EOFDirections = res.eofDirections
	diag.CloseReason = res.closeReason
	diag.CloseDirection = res.closeDirection
	if res.errorType != "" {
		et := res.errorType
		diag.ErrorType = &et
	}
}

func readRequestLine(r *bufio.Reader, maxBytes int) (string, error) {
	var out []byte
	for {
		slice, err := r.ReadSlice('\n')
		if len(slice) > 0 {
			if len(out)+len(slice) > maxBytes {
				return "", newCodedError(egressdiag.ErrProtocol, "request line too long", nil)
			}
			out = append(out, slice...)
		}
		if err == nil {
			return string(out), nil
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err == io.EOF {
			return "", newCodedError(egressdiag.ErrEOF, "unexpected EOF reading request line", err)
		}
		return "", classifyTransportError(err)
	}
}

func hasControlChars(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] >= 0x7f {
			return true
		}
	}
	return false
}

func parseRequestLine(line string) (method, target, version string, err error) {
	if !strings.HasSuffix(line, "\r\n") {
		return "", "", "", newCodedError(egressdiag.ErrProtocol, "invalid request line ending", nil)
	}
	trimmed := strings.TrimSuffix(line, "\r\n")
	if hasControlChars(trimmed) {
		return "", "", "", newCodedError(egressdiag.ErrProtocol, "control characters in request line", nil)
	}
	parts := strings.Split(trimmed, " ")
	if len(parts) != 3 {
		return "", "", "", newCodedError(egressdiag.ErrProtocol, "malformed request line", nil)
	}
	method, target, version = parts[0], parts[1], parts[2]
	if method == "" || target == "" {
		return "", "", "", newCodedError(egressdiag.ErrProtocol, "empty method or target", nil)
	}
	for i := 0; i < len(method); i++ {
		c := method[i]
		if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return "", "", "", newCodedError(egressdiag.ErrProtocol, "invalid HTTP method", nil)
		}
	}
	if version != "HTTP/1.0" && version != "HTTP/1.1" {
		return "", "", "", newCodedError(egressdiag.ErrProtocol, "unsupported HTTP version", nil)
	}
	return method, target, version, nil
}

func readRequestHeaders(r *bufio.Reader, maxBytes int) ([]string, error) {
	var headers []string
	total := 0
	for {
		line, err := readRequestLine(r, maxRequestLineBytes)
		if err != nil {
			return nil, err
		}
		total += len(line)
		if total > maxBytes {
			return nil, newCodedError(egressdiag.ErrProtocol, "headers too large", nil)
		}
		if line == "\r\n" {
			return headers, nil
		}
		if !strings.HasSuffix(line, "\r\n") || !strings.Contains(line, ":") {
			return nil, newCodedError(egressdiag.ErrProtocol, "malformed header line", nil)
		}
		headers = append(headers, line)
	}
}

func parseConnectTarget(target string) (string, int, error) {
	if target == "" || strings.ContainsAny(target, "@/\\?# \t\r\n") || hasControlChars(target) {
		return "", 0, newCodedError(egressdiag.ErrProtocol, "invalid CONNECT target", nil)
	}
	var host, portStr string
	if strings.HasPrefix(target, "[") {
		h, p, err := net.SplitHostPort(target)
		if err != nil {
			// Also allow bare [ipv6] defaulting to 443 only if properly bracketed without port?
			// RFC 9110 requires host:port for CONNECT; reject malformed bracketed targets.
			return "", 0, newCodedError(egressdiag.ErrProtocol, "invalid IPv6 CONNECT target", err)
		}
		if _, err := netip.ParseAddr(h); err != nil {
			return "", 0, newCodedError(egressdiag.ErrProtocol, "invalid IPv6 literal in CONNECT target", err)
		}
		host, portStr = h, p
	} else if strings.Contains(target, ":") {
		h, p, err := net.SplitHostPort(target)
		if err != nil {
			return "", 0, newCodedError(egressdiag.ErrProtocol, "invalid CONNECT authority", err)
		}
		host, portStr = h, p
	} else {
		host = target
		portStr = "443"
	}
	if host == "" {
		return "", 0, newCodedError(egressdiag.ErrProtocol, "empty CONNECT host", nil)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return "", 0, newCodedError(egressdiag.ErrProtocol, "invalid CONNECT port", err)
	}
	return host, port, nil
}

func parseHTTPTarget(target string) (*url.URL, string, int, error) {
	u, err := url.Parse(target)
	if err != nil || u.Scheme != "http" || u.Hostname() == "" || u.User != nil {
		return nil, "", 0, newCodedError(egressdiag.ErrPolicy, "invalid HTTP proxy target", err)
	}
	port := 80
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return nil, "", 0, newCodedError(egressdiag.ErrPolicy, "invalid HTTP target port", err)
		}
		port = n
	}
	return u, u.Hostname(), port, nil
}
