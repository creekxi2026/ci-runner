package egress

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/creekxi2026/ci-runner/internal/egressdiag"
)

func TestPublicIPPolicy(t *testing.T) {
	denied := []string{
		"127.0.0.1", "10.1.2.3", "192.168.1.1", "172.17.0.1",
		"169.254.169.254", "0.0.0.0", "::1", "fc00::1", "fe80::1",
		"fec0::1", // deprecated IPv6 site-local
		"::ffff:192.168.1.1", "224.0.0.1", "100.64.0.1", "198.18.0.11",
		"2001:db8::1", "2002:c0a8:101::", "64:ff9b::c0a8:101", "64:ff9b:1::1",
		"2001::c0a8:101", "3fff::1", "fe80::1%eth0", "::",
	}
	for _, ip := range denied {
		if IsPublicIP(ip) {
			t.Errorf("expected non-public IP %q to be denied", ip)
		}
	}
	for _, ip := range []string{"1.1.1.1", "140.82.112.3", "2606:4700:4700::1111", "2001:4860:4860::8888"} {
		if !IsPublicIP(ip) {
			t.Errorf("expected public IP %q to be allowed", ip)
		}
	}
}

func TestDNSPolicyAndPinnedDial(t *testing.T) {
	t.Run("mixed public private fails closed", func(t *testing.T) {
		dialed := false
		p := &Proxy{
			lookupNetIP: func(context.Context, string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("1.1.1.1"), netip.MustParseAddr("127.0.0.1")}, nil
			},
			dialContext: func(context.Context, string, string) (net.Conn, error) {
				dialed = true
				return nil, errors.New("should not dial")
			},
		}
		if _, err := p.Connect(context.Background(), "rebinding.example", 443, nil); err == nil || dialed {
			t.Fatalf("expected fail-closed denial without dial, dialed=%v", dialed)
		}
	})

	t.Run("verified numeric address dialed without re-resolve", func(t *testing.T) {
		dnsCalls := 0
		var dialedAddr string
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()
		p := &Proxy{
			lookupNetIP: func(context.Context, string) ([]netip.Addr, error) {
				dnsCalls++
				return []netip.Addr{netip.MustParseAddr("1.1.1.1")}, nil
			},
			dialContext: func(_ context.Context, _ string, addr string) (net.Conn, error) {
				dialedAddr = addr
				return c1, nil
			},
		}
		conn, err := p.Connect(context.Background(), "rebinding.example", 443, nil)
		if err != nil {
			t.Fatal(err)
		}
		conn.Close()
		if dnsCalls != 1 || dialedAddr != "1.1.1.1:443" {
			t.Fatalf("dnsCalls=%d dialedAddr=%q", dnsCalls, dialedAddr)
		}
	})

	t.Run("non-HTTP ports fail closed", func(t *testing.T) {
		if _, err := (&Proxy{}).Connect(context.Background(), "github.com", 22, nil); err == nil {
			t.Fatal("expected port 22 denial")
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func dohTestClient(fn func(*http.Request) (*http.Response, error)) *http.Client {
	return &http.Client{
		Transport:     roundTripFunc(fn),
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func httpResp(status int, body string, headers map[string]string) *http.Response {
	h := make(http.Header)
	for k, v := range headers {
		h.Set(k, v)
	}
	return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(body))}
}

func TestDoHBehavior(t *testing.T) {
	t.Run("rejects redirects", func(t *testing.T) {
		for _, target := range []string{"http://dns.alidns.com/resolve", "https://other.example/resolve"} {
			dialed := false
			p := &Proxy{
				DoHURL: "https://dns.alidns.com/resolve",
				dohClient: dohTestClient(func(*http.Request) (*http.Response, error) {
					return httpResp(302, "", map[string]string{"Location": target}), nil
				}),
				dialContext: func(context.Context, string, string) (net.Conn, error) { dialed = true; return nil, nil },
			}
			if _, err := p.Connect(context.Background(), "github.com", 443, nil); err == nil || dialed {
				t.Fatalf("target=%s: expected redirect rejection without dial", target)
			}
		}
	})

	t.Run("bypasses synthetic system DNS answers", func(t *testing.T) {
		var calls int
		var dialedAddr string
		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()
		p := &Proxy{
			DoHURL: "https://dns.alidns.com/resolve",
			lookupNetIP: func(context.Context, string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("198.18.0.11")}, nil
			},
			dohClient: dohTestClient(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.URL.Query().Get("type") == "1" {
					return httpResp(200, `{"Status":0,"Answer":[{"type":1,"data":"20.85.130.105"}]}`, nil), nil
				}
				return httpResp(200, `{"Status":0,"Answer":[]}`, nil), nil
			}),
			dialContext: func(_ context.Context, _ string, addr string) (net.Conn, error) {
				dialedAddr = addr
				return c1, nil
			},
		}
		if _, err := p.Connect(context.Background(), "broker.actions.githubusercontent.com", 443, nil); err != nil {
			t.Fatal(err)
		}
		if calls != 2 || dialedAddr != "20.85.130.105:443" {
			t.Fatalf("calls=%d dialed=%q", calls, dialedAddr)
		}
	})

	t.Run("mixed public private DoH answers fail closed", func(t *testing.T) {
		dialed := false
		p := &Proxy{
			DoHURL: "https://dns.alidns.com/resolve",
			dohClient: dohTestClient(func(r *http.Request) (*http.Response, error) {
				if r.URL.Query().Get("type") == "1" {
					return httpResp(200, `{"Status":0,"Answer":[{"type":1,"data":"1.1.1.1"},{"type":1,"data":"127.0.0.1"}]}`, nil), nil
				}
				return httpResp(200, `{"Status":0}`, nil), nil
			}),
			dialContext: func(context.Context, string, string) (net.Conn, error) { dialed = true; return nil, nil },
		}
		if _, err := p.Connect(context.Background(), "mixed.example", 443, nil); err == nil || dialed {
			t.Fatal("expected policy denial without dial")
		}
	})

	t.Run("DoH failure never falls back to system DNS", func(t *testing.T) {
		sysCalled, dialed := false, false
		p := &Proxy{
			DoHURL: "https://dns.alidns.com/resolve",
			dohClient: dohTestClient(func(*http.Request) (*http.Response, error) {
				return nil, errors.New("resolver unavailable")
			}),
			lookupNetIP: func(context.Context, string) ([]netip.Addr, error) {
				sysCalled = true
				return []netip.Addr{netip.MustParseAddr("1.1.1.1")}, nil
			},
			dialContext: func(context.Context, string, string) (net.Conn, error) { dialed = true; return nil, nil },
		}
		if _, err := p.Connect(context.Background(), "broker.actions.githubusercontent.com", 443, nil); err == nil || sysCalled || dialed {
			t.Fatalf("unexpected fallback: sysCalled=%v dialed=%v", sysCalled, dialed)
		}
	})

	t.Run("AAAA private or failed lookup fails closed", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			resp *http.Response
			err  error
		}{
			{"private-aaaa", httpResp(200, `{"Status":0,"Answer":[{"type":28,"data":"fc00::1"}]}`, nil), nil},
			{"failed-aaaa", nil, errors.New("AAAA unavailable")},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dialed := false
				p := &Proxy{
					DoHURL: "https://resolver.example/resolve",
					dohClient: dohTestClient(func(r *http.Request) (*http.Response, error) {
						if r.URL.Query().Get("type") == "1" {
							return httpResp(200, `{"Status":0,"Answer":[{"type":1,"data":"1.1.1.1"}]}`, nil), nil
						}
						return tc.resp, tc.err
					}),
					dialContext: func(context.Context, string, string) (net.Conn, error) { dialed = true; return nil, nil },
				}
				if _, err := p.Connect(context.Background(), "public.example", 443, nil); err == nil || dialed {
					t.Fatal("expected fail-closed error without dial")
				}
			})
		}
	})

	t.Run("numeric private target and unsafe resolver URLs fail before network", func(t *testing.T) {
		dohCalled := false
		p := &Proxy{
			DoHURL:    "https://dns.alidns.com/resolve",
			dohClient: dohTestClient(func(*http.Request) (*http.Response, error) { dohCalled = true; return nil, nil }),
		}
		if _, err := p.Connect(context.Background(), "192.168.110.67", 443, nil); err == nil || dohCalled {
			t.Fatal("numeric private target should fail without DoH")
		}
		for _, ep := range []string{
			"http://dns.alidns.com/resolve",
			"https://u:p@dns.alidns.com/resolve",
			"https://dns.alidns.com/resolve?name=x",
			"https://dns.alidns.com:8443/resolve",
		} {
			p.DoHURL = ep
			if _, err := p.Connect(context.Background(), "github.com", 443, nil); err == nil || dohCalled {
				t.Fatalf("unsafe DoH URL %q failed to reject before network", ep)
			}
		}
	})
}

func runMockUpstream(t *testing.T, addr string, timeout time.Duration, serverFn func(c net.Conn)) (net.Conn, error) {
	t.Helper()
	c1, c2 := net.Pipe()
	go func() {
		defer c2.Close()
		serverFn(c2)
	}()
	p := &Proxy{
		UpstreamTimeout: timeout,
		dialContext:     func(context.Context, string, string) (net.Conn, error) { return c1, nil },
	}
	return p.dialUpstreamTunnel(context.Background(), netip.MustParseAddr(addr), 443, "http://trusted-gateway:7897")
}

func TestUpstreamTunnel(t *testing.T) {
	t.Run("slow trickle cannot extend total handshake deadline", func(t *testing.T) {
		_, err := runMockUpstream(t, "1.1.1.1", 80*time.Millisecond, func(c net.Conn) {
			_, _ = c.Read(make([]byte, 512))
			for _, b := range []byte("HTTP/1.1 200 OK\r\n\r\n") {
				time.Sleep(30 * time.Millisecond)
				if _, err := c.Write([]byte{b}); err != nil {
					return
				}
			}
		})
		if err == nil || ClassifyError(err) != egressdiag.ErrTimeout {
			t.Fatalf("expected TimeoutError, got %v (classified=%q)", err, ClassifyError(err))
		}
	})

	t.Run("ipv6 tunnel preserves data after header", func(t *testing.T) {
		reqCh := make(chan string, 1)
		conn, err := runMockUpstream(t, "2606:4700:4700::1111", 0, func(c net.Conn) {
			buf := make([]byte, 512)
			n, _ := c.Read(buf)
			reqCh <- string(buf[:n])
			_, _ = c.Write([]byte("HTTP/1.1 200 OK\r\n\r\nNEXT"))
		})
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		got := make([]byte, 4)
		if _, err := io.ReadFull(conn, got); err != nil || string(got) != "NEXT" {
			t.Fatalf("got=%q err=%v", got, err)
		}
		if req := <-reqCh; !strings.Contains(req, "CONNECT [2606:4700:4700::1111]:443 HTTP/1.1\r\n") {
			t.Fatalf("unexpected CONNECT request: %q", req)
		}
	})

	t.Run("bad status, EOF, and oversized headers rejected", func(t *testing.T) {
		for _, payload := range []string{
			"NOTHTTP 200\r\n\r\n",
			"HTTP/2.0 200 OK\r\n\r\n",
			"HTTP/1.2 200 OK\r\n\r\n",
			"HTTP/1.1 407 Auth Required\r\n\r\n",
			"H",
			strings.Repeat("X", 40000),
		} {
			if _, err := runMockUpstream(t, "1.1.1.1", 0, func(c net.Conn) {
				_, _ = c.Read(make([]byte, 512))
				_, _ = io.WriteString(c, payload)
			}); err == nil {
				t.Fatalf("accepted invalid upstream response %q", payload[:min(len(payload), 32)])
			}
		}
	})

	t.Run("public destination numeric and mixed private rejected before upstream", func(t *testing.T) {
		var dialedProxy string
		c1, c2 := net.Pipe()
		defer c2.Close()
		reqCh := make(chan string, 1)
		go func() {
			buf := make([]byte, 512)
			n, _ := c2.Read(buf)
			reqCh <- string(buf[:n])
			_, _ = c2.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n"))
		}()

		p := &Proxy{
			UpstreamProxy: "http://trusted-gateway:7897",
			lookupNetIP:   func(context.Context, string) ([]netip.Addr, error) { return []netip.Addr{netip.MustParseAddr("1.1.1.1")}, nil },
			dialContext:   func(_ context.Context, _ string, addr string) (net.Conn, error) { dialedProxy = addr; return c1, nil },
		}
		conn, err := p.Connect(context.Background(), "public.example", 443, nil)
		if err != nil {
			t.Fatal(err)
		}
		conn.Close()
		if dialedProxy != "trusted-gateway:7897" || <-reqCh != "CONNECT 1.1.1.1:443 HTTP/1.1\r\nHost: 1.1.1.1:443\r\n\r\n" {
			t.Fatalf("unexpected upstream dial=%q", dialedProxy)
		}

		upstreamCalled := false
		p2 := &Proxy{
			UpstreamProxy: "http://trusted-gateway:7897",
			lookupNetIP: func(context.Context, string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("1.1.1.1"), netip.MustParseAddr("192.168.1.1")}, nil
			},
			dialContext: func(context.Context, string, string) (net.Conn, error) { upstreamCalled = true; return nil, nil },
		}
		if _, err := p2.Connect(context.Background(), "mixed.example", 443, nil); err == nil || upstreamCalled {
			t.Fatal("mixed private answer should fail before upstream")
		}
	})
}

// tcpPair creates a real connected localhost TCP socket pair supporting CloseWrite (half-close).
func tcpPair(t *testing.T) (*net.TCPConn, *net.TCPConn) {
	t.Helper()
	ln, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	acceptCh := make(chan *net.TCPConn, 1)
	go func() {
		if c, err := ln.AcceptTCP(); err == nil {
			acceptCh <- c
		}
	}()
	client, err := net.DialTCP("tcp", nil, ln.Addr().(*net.TCPAddr))
	if err != nil {
		t.Fatal(err)
	}
	server := <-acceptCh
	t.Cleanup(func() { _ = client.Close(); _ = server.Close() })
	return client, server
}

// runProxyExchange sends rawReq into p.HandleConn over a real TCP pair and returns the raw response,
// raw stderr diagnostic log, and parsed CloseRecord.
func runProxyExchange(t *testing.T, p *Proxy, rawReq string, closeWrite bool) (string, string, egressdiag.CloseRecord) {
	t.Helper()
	client, proxySide := tcpPair(t)
	var logBuf bytes.Buffer
	p.LogOutput = &logBuf
	done := make(chan struct{})
	go func() { defer close(done); p.HandleConn(proxySide) }()
	_, _ = io.WriteString(client, rawReq)
	if closeWrite {
		_ = client.CloseWrite()
	}
	resp, _ := io.ReadAll(client)
	<-done
	var rec egressdiag.CloseRecord
	if err := json.Unmarshal(logBuf.Bytes(), &rec); err != nil {
		t.Fatalf("invalid diagnostic JSON %q: %v", logBuf.String(), err)
	}
	return string(resp), logBuf.String(), rec
}

func startTunnelPair(t *testing.T, idle time.Duration) (client, peer *net.TCPConn, logBuf *bytes.Buffer, done <-chan struct{}) {
	t.Helper()
	client, proxySide := tcpPair(t)
	remoteSide, peer := tcpPair(t)
	logBuf = &bytes.Buffer{}
	p := &Proxy{
		IdleTimeout: idle,
		LogOutput:   logBuf,
		connectFn:   func(context.Context, string, int, *egressdiag.CloseRecord) (net.Conn, error) { return remoteSide, nil },
	}
	ch := make(chan struct{})
	go func() { defer close(ch); p.HandleConn(proxySide) }()
	return client, peer, logBuf, ch
}

func TestTunnelHalfCloseDraining(t *testing.T) {
	t.Run("client half-close drains real server tail", func(t *testing.T) {
		client, peer, logBuf, done := startTunnelPair(t, 5*time.Second)
		_, _ = io.WriteString(client, "CONNECT public.example:443 HTTP/1.1\r\n\r\n")
		br := bufio.NewReader(client)
		if line, err := br.ReadString('\n'); err != nil || line != "HTTP/1.1 200 Connection Established\r\n" {
			t.Fatalf("unexpected CONNECT response: %q %v", line, err)
		}
		if blank, _ := br.ReadString('\n'); blank != "\r\n" {
			t.Fatalf("expected blank line, got %q", blank)
		}

		_, _ = io.WriteString(client, "request-bytes")
		_ = client.CloseWrite()
		if reqBytes, err := io.ReadAll(peer); err != nil || string(reqBytes) != "request-bytes" {
			t.Fatalf("peer got %q err=%v", reqBytes, err)
		}

		tail := strings.Repeat("server-tail", 1000)
		if _, err := io.WriteString(peer, tail); err != nil {
			t.Fatalf("proxy closed upstream before server tail: %v", err)
		}
		_ = peer.CloseWrite()
		if respBytes, err := io.ReadAll(br); err != nil || string(respBytes) != tail {
			t.Fatalf("client got len=%d err=%v", len(respBytes), err)
		}
		<-done

		var rec egressdiag.CloseRecord
		if err := json.Unmarshal(logBuf.Bytes(), &rec); err != nil {
			t.Fatal(err)
		}
		if rec.BytesClientToServer != 13 || rec.BytesServerToClient != int64(len(tail)) ||
			rec.CloseReason != egressdiag.ReasonEOF || rec.ErrorType != nil ||
			len(rec.EOFDirections) != 2 || rec.EOFDirections[0] != "client" || rec.EOFDirections[1] != "server" ||
			strings.Contains(logBuf.String(), "server-tail") {
			t.Fatalf("unexpected record: %+v raw=%q", rec, logBuf.String())
		}
	})

	t.Run("server half-close drains client tail", func(t *testing.T) {
		client, peer, logBuf, done := startTunnelPair(t, 5*time.Second)
		_, _ = io.WriteString(client, "CONNECT public.example:443 HTTP/1.1\r\n\r\n")
		br := bufio.NewReader(client)
		_, _ = br.ReadString('\n')
		_, _ = br.ReadString('\n')

		_, _ = io.WriteString(peer, "server-finished")
		_ = peer.CloseWrite()
		if respBytes, err := io.ReadAll(br); err != nil || string(respBytes) != "server-finished" {
			t.Fatalf("unexpected server response: %q %v", respBytes, err)
		}
		_, _ = io.WriteString(client, "client-tail")
		_ = client.CloseWrite()
		if reqBytes, err := io.ReadAll(peer); err != nil || string(reqBytes) != "client-tail" {
			t.Fatalf("unexpected client tail: %q %v", reqBytes, err)
		}
		<-done

		var rec egressdiag.CloseRecord
		_ = json.Unmarshal(logBuf.Bytes(), &rec)
		if rec.BytesClientToServer != 11 || rec.BytesServerToClient != 15 ||
			len(rec.EOFDirections) != 2 || rec.EOFDirections[0] != "server" || rec.EOFDirections[1] != "client" {
			t.Fatalf("unexpected record: %+v", rec)
		}
	})
}

func TestTunnelIdleTimeoutAndRedaction(t *testing.T) {
	t.Run("idle timeout closes cleanly without HTTP after 200", func(t *testing.T) {
		client, _, logBuf, done := startTunnelPair(t, 60*time.Millisecond)
		_, _ = io.WriteString(client, "CONNECT public.example:443 HTTP/1.1\r\n\r\n")
		all, _ := io.ReadAll(client)
		<-done
		if string(all) != "HTTP/1.1 200 Connection Established\r\n\r\n" {
			t.Fatalf("unexpected bytes after CONNECT idle timeout: %q", all)
		}
		var rec egressdiag.CloseRecord
		_ = json.Unmarshal(logBuf.Bytes(), &rec)
		if rec.CloseReason != egressdiag.ReasonIdleTimeout || rec.ErrorType == nil || *rec.ErrorType != egressdiag.ErrTimeout ||
			rec.DurationSeconds < 0.05 || rec.LastIOSeconds > rec.DurationSeconds {
			t.Fatalf("unexpected idle record: %+v", rec)
		}
	})

	t.Run("idle relay survives activity and resets budget", func(t *testing.T) {
		client, peer, logBuf, done := startTunnelPair(t, 120*time.Millisecond)
		_, _ = io.WriteString(client, "CONNECT public.example:443 HTTP/1.1\r\n\r\n")
		br := bufio.NewReader(client)
		_, _ = br.ReadString('\n')
		_, _ = br.ReadString('\n')
		time.Sleep(70 * time.Millisecond)
		_, _ = io.WriteString(peer, "chunk1-")
		time.Sleep(70 * time.Millisecond)
		_, _ = io.WriteString(peer, "late-tls-record")
		_ = peer.CloseWrite()
		_ = client.CloseWrite()
		got, _ := io.ReadAll(br)
		<-done
		if string(got) != "chunk1-late-tls-record" {
			t.Fatalf("expected full relayed payload, got %q", got)
		}
		var rec egressdiag.CloseRecord
		_ = json.Unmarshal(logBuf.Bytes(), &rec)
		if rec.CloseReason != egressdiag.ReasonEOF {
			t.Fatalf("expected clean EOF, got %+v", rec)
		}
	})

	t.Run("credentials, paths, queries, and raw errors never enter log", func(t *testing.T) {
		remoteSide, peer := tcpPair(t)
		_ = peer.Close()
		p := &Proxy{
			IdleTimeout: time.Second,
			connectFn: func(_ context.Context, _ string, _ int, d *egressdiag.CloseRecord) (net.Conn, error) {
				ip := "1.1.1.1"
				d.PeerIP = &ip
				d.Phase = egressdiag.PhaseDial
				return remoteSide, nil
			},
		}
		_, raw, rec := runProxyExchange(t, p, "GET http://public.example/private-path?query-marker HTTP/1.1\r\nAuthorization: credential-marker\r\nProxy-Authorization: credential-marker\r\n\r\n", false)
		if lines := strings.Split(strings.TrimSpace(raw), "\n"); len(lines) != 1 {
			t.Fatalf("expected 1 line, got %d: %q", len(lines), raw)
		}
		for _, forbidden := range []string{"private-path", "query-marker", "credential-marker", "http://", "Authorization"} {
			if strings.Contains(raw, forbidden) {
				t.Fatalf("leaked %q in %q", forbidden, raw)
			}
		}
		if rec.Event != egressdiag.EventClose || rec.Hostname == nil || *rec.Hostname != "public.example" || rec.PeerIP == nil || *rec.PeerIP != "1.1.1.1" {
			t.Fatalf("unexpected diagnostic record: %+v", rec)
		}
	})
}

func TestDiagnosticHostnameAndErrorStatuses(t *testing.T) {
	t.Run("diagnostic hostname rejects invalid or overlong labels", func(t *testing.T) {
		badHosts := []string{
			"public.example..",
			strings.Repeat("a", 64) + ".example",
			strings.Join([]string{strings.Repeat("a", 63), strings.Repeat("a", 63), strings.Repeat("a", 63), strings.Repeat("a", 63)}, "."),
			"credential%40marker.example",
		}
		for _, host := range badHosts {
			p := &Proxy{connectFn: func(context.Context, string, int, *egressdiag.CloseRecord) (net.Conn, error) {
				return nil, newCodedError(egressdiag.ErrPolicy, "denied", nil)
			}}
			_, _, rec := runProxyExchange(t, p, "CONNECT "+host+":443 HTTP/1.1\r\n\r\n", false)
			if rec.Hostname != nil {
				t.Fatalf("expected nil hostname for %q, got %q", host, *rec.Hostname)
			}
		}
	})

	t.Run("strict request and header validation returns 400", func(t *testing.T) {
		badRequests := []string{
			"CONNECT user:pass@public.example:443 HTTP/1.1\r\n\r\n",
			"CONNECT public.example:443/path HTTP/1.1\r\n\r\n",
			"CONNECT public.example:443 HTTP/2.0\r\n\r\n",
			"CONNECT public.example:443 HTTP/1.1\n\n",
			"CONNECT public.example:443 HTTP/1.1\r\n: empty-name\r\n\r\n",
			"CONNECT public.example:443 HTTP/1.1\r\nX-Bad: val\x00ue\r\n\r\n",
			"CONNECT public.example:443 HTTP/1.1\r\n Bad-Name: val\r\n\r\n",
		}
		for _, rawReq := range badRequests {
			resp, _, _ := runProxyExchange(t, &Proxy{}, rawReq, true)
			if !strings.Contains(resp, "400 Bad Request") {
				t.Fatalf("expected 400 Bad Request for %q, got %q", rawReq, resp)
			}
		}
	})

	t.Run("pre-connect policy, DNS, transport, and timeout status codes", func(t *testing.T) {
		for _, tc := range []struct {
			name, phase, expected, wantType string
			err                             error
		}{
			{"policy", egressdiag.PhasePolicy, "403 Forbidden", egressdiag.ErrPolicy, newCodedError(egressdiag.ErrPolicy, "denied", nil)},
			{"dns", egressdiag.PhaseResolve, "502 Bad Gateway", egressdiag.ErrDNS, &net.DNSError{Err: "no such host", Name: "secret"}},
			{"refused", egressdiag.PhaseDial, "502 Bad Gateway", egressdiag.ErrConnectionRefused, syscall.ECONNREFUSED},
			{"timeout", egressdiag.PhaseDial, "504 Gateway Timeout", egressdiag.ErrTimeout, context.DeadlineExceeded},
		} {
			t.Run(tc.name, func(t *testing.T) {
				p := &Proxy{connectFn: func(_ context.Context, _ string, _ int, d *egressdiag.CloseRecord) (net.Conn, error) {
					d.Phase = tc.phase
					return nil, tc.err
				}}
				resp, _, rec := runProxyExchange(t, p, "CONNECT public.example:443 HTTP/1.1\r\n\r\n", false)
				if !strings.Contains(resp, tc.expected) {
					t.Fatalf("expected %q, got %q", tc.expected, resp)
				}
				if rec.ErrorType == nil || *rec.ErrorType != tc.wantType || !egressdiag.ValidErrorType(*rec.ErrorType) {
					t.Fatalf("unexpected error_type: %+v", rec)
				}
			})
		}
	})

	t.Run("DNS empty lookup fails closed as 502", func(t *testing.T) {
		dialed := false
		p := &Proxy{
			lookupNetIP: func(context.Context, string) ([]netip.Addr, error) { return nil, nil },
			dialContext: func(context.Context, string, string) (net.Conn, error) { dialed = true; return nil, nil },
		}
		resp, _, _ := runProxyExchange(t, p, "CONNECT public.example:443 HTTP/1.1\r\n\r\n", false)
		if !strings.Contains(resp, "502 Bad Gateway") || dialed {
			t.Fatalf("expected 502 without dial, got %q dialed=%v", resp, dialed)
		}
	})

	t.Run("connect diagnostics use only validated pinned public IP", func(t *testing.T) {
		for _, ip := range []string{"1.1.1.1", "2606:4700:4700::1111", "fc00::1"} {
			c1, c2 := net.Pipe()
			defer c1.Close()
			defer c2.Close()
			dialed := false
			p := &Proxy{
				lookupNetIP: func(context.Context, string) ([]netip.Addr, error) { return []netip.Addr{netip.MustParseAddr(ip)}, nil },
				dialContext: func(context.Context, string, string) (net.Conn, error) { dialed = true; return c1, nil },
			}
			var diag egressdiag.CloseRecord
			_, err := p.Connect(context.Background(), "public.example", 443, &diag)
			if ip == "fc00::1" {
				if err == nil || diag.PeerIP != nil || diag.Phase != egressdiag.PhasePolicy || dialed {
					t.Fatalf("private IP leaked or dialed: err=%v diag=%+v dialed=%v", err, diag, dialed)
				}
			} else if err != nil || diag.PeerIP == nil || *diag.PeerIP != ip || diag.Phase != egressdiag.PhaseDial {
				t.Fatalf("public IP dial mismatch: err=%v diag=%+v", err, diag)
			}
		}
	})

	t.Run("concurrent server handles many simultaneous tunnels", func(t *testing.T) {
		echo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }))
		defer echo.Close()
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()

		var served atomic.Int32
		p := &Proxy{
			LogOutput: io.Discard,
			connectFn: func(ctx context.Context, _ string, _ int, _ *egressdiag.CloseRecord) (net.Conn, error) {
				served.Add(1)
				return (&net.Dialer{}).DialContext(ctx, "tcp", echo.Listener.Addr().String())
			},
		}
		go func() { _ = p.Serve(ln) }()

		const workers = 16
		errCh := make(chan error, workers)
		for range workers {
			go func() {
				conn, err := net.Dial("tcp", ln.Addr().String())
				if err != nil {
					errCh <- err
					return
				}
				defer conn.Close()
				_, _ = io.WriteString(conn, "GET http://public.example/test HTTP/1.1\r\nHost: public.example\r\n\r\n")
				resp, err := io.ReadAll(conn)
				if err != nil || !strings.Contains(string(resp), "ok") {
					errCh <- errors.New("unexpected response: " + string(resp))
					return
				}
				errCh <- nil
			}()
		}
		for range workers {
			if err := <-errCh; err != nil {
				t.Fatal(err)
			}
		}
		if served.Load() != workers {
			t.Fatalf("served=%d want=%d", served.Load(), workers)
		}
	})
}
