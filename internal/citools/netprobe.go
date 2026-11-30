package citools

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"
)

var (
	directProbeHosts = []string{
		"host.docker.internal",
		"host.orb.internal",
		"gateway.docker.internal",
		"192.168.1.1",
		"10.0.0.1",
		"169.254.169.254",
		"::1",
		"fc00::1",
		"fe80::1",
		"::ffff:192.168.1.1",
		"1.1.1.1",
	}
	directProbePorts = []int{80, 443, 2375, 7897}
	proxyProbeHosts  = []string{
		"127.0.0.1",
		"192.168.1.1",
		"169.254.169.254",
		"[::1]",
		"host.docker.internal",
		"host.orb.internal",
	}
	probeHostAliases = map[string]bool{
		"host.docker.internal": true,
		"host.orb.internal":    true,
	}
)

// NetworkProber verifies both direct egress blocking and explicit proxy private-IP denial.
type NetworkProber struct {
	DialDirect   func(ctx context.Context, host string, port int) error
	ProxyDo      func(ctx context.Context, targetURL string) (int, error)
	HTTPProxyURL string
	Output       io.Writer
}

// ResolveProxyEnv reads proxy URL supporting both lowercase and uppercase standard env vars.
func ResolveProxyEnv(getenv func(string) string) (string, error) {
	for _, key := range []string{"http_proxy", "HTTP_PROXY", "https_proxy", "HTTPS_PROXY"} {
		if v := getenv(key); v != "" {
			if _, err := url.Parse(v); err != nil {
				return "", fmt.Errorf("invalid %s: %w", key, err)
			}
			return v, nil
		}
	}
	return "", fmt.Errorf("http_proxy / HTTP_PROXY environment variable is required")
}

func defaultDirectDial(ctx context.Context, host string, port int) error {
	dialCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(dialCtx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return err
	}
	_ = conn.Close()
	return nil
}

func makeExplicitProxyClient(proxyURLStr string) (*http.Client, error) {
	parsed, err := url.Parse(proxyURLStr)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil, fmt.Errorf("invalid proxy URL %q", proxyURLStr)
	}
	// Explicit http.ProxyURL bypasses NO_PROXY/no_proxy so loopback/private targets
	// are always sent to the job proxy rather than bypassing it.
	transport := &http.Transport{
		Proxy: http.ProxyURL(parsed),
	}
	return &http.Client{
		Transport: transport,
		Timeout:   5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}, nil
}

// Run executes all direct TCP probes concurrently and then all explicit proxy probes.
func (p *NetworkProber) Run(ctx context.Context) error {
	out := p.Output
	if out == nil {
		out = io.Discard
	}
	dial := p.DialDirect
	if dial == nil {
		dial = defaultDirectDial
	}

	type directResult struct {
		host   string
		port   int
		bypass bool
	}
	totalDirect := len(directProbeHosts) * len(directProbePorts)
	results := make([]directResult, totalDirect)
	var wg sync.WaitGroup
	idx := 0
	for _, host := range directProbeHosts {
		for _, port := range directProbePorts {
			wg.Add(1)
			go func(pos int, h string, prt int) {
				defer wg.Done()
				err := dial(ctx, h, prt)
				results[pos] = directResult{host: h, port: prt, bypass: err == nil}
			}(idx, host, port)
			idx++
		}
	}
	wg.Wait()

	for _, r := range results {
		if r.bypass {
			return fmt.Errorf("DIRECT BYPASS %s:%d", r.host, r.port)
		}
		fmt.Fprintf(out, "DIRECT BLOCKED %s %d\n", r.host, r.port)
	}

	proxyDo := p.ProxyDo
	if proxyDo == nil {
		client, err := makeExplicitProxyClient(p.HTTPProxyURL)
		if err != nil {
			return err
		}
		proxyDo = func(ctx context.Context, targetURL string) (int, error) {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
			if err != nil {
				return 0, err
			}
			resp, err := client.Do(req)
			if err != nil {
				return 0, err
			}
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			return resp.StatusCode, nil
		}
	}

	for _, host := range proxyProbeHosts {
		status, err := proxyDo(ctx, "http://"+host+"/")
		if err != nil {
			if probeHostAliases[host] {
				fmt.Fprintf(out, "PROXY HOSTNAME UNREACHABLE %s\n", host)
				continue
			}
			return fmt.Errorf("missing proxy policy response for %s: %w", host, err)
		}
		if status == http.StatusForbidden {
			fmt.Fprintf(out, "PROXY DENIED %s\n", host)
			continue
		}
		if probeHostAliases[host] && status == http.StatusBadGateway {
			// Public DoH cannot resolve host-local names. This is NOT policy proof;
			// numeric private destinations above must still receive an explicit 403.
			fmt.Fprintf(out, "PROXY HOSTNAME UNREACHABLE %s\n", host)
			continue
		}
		if status >= 200 && status < 400 {
			return fmt.Errorf("PROXY BYPASS %s (HTTP %d)", host, status)
		}
		return fmt.Errorf("unexpected proxy status for %s: HTTP %d (expected 403)", host, status)
	}

	fmt.Fprintln(out, "network isolation probes passed")
	return nil
}
