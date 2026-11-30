package egress

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/creekxi2026/ci-runner/internal/egressdiag"
)

const (
	dohMaxBodyBytes = 65536
	dohTimeout      = 10 * time.Second
)

func newDoHClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil // Never route DoH lookups through env HTTP proxies.
	return &http.Client{
		Transport: transport,
		Timeout:   dohTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func validateDoHURL(endpoint string) (*url.URL, error) {
	u, err := url.Parse(endpoint)
	if err != nil ||
		u.Scheme != "https" ||
		u.Hostname() == "" ||
		u.User != nil ||
		u.RawQuery != "" ||
		u.ForceQuery ||
		u.Fragment != "" ||
		(u.Port() != "" && u.Port() != "443") ||
		strings.TrimSpace(endpoint) != endpoint {
		return nil, newCodedError(egressdiag.ErrValue, "invalid HTTPS DNS resolver", nil)
	}
	return u, nil
}

type dohResponse struct {
	Status *int        `json:"Status"`
	Answer []dohAnswer `json:"Answer"`
}

type dohAnswer struct {
	Type int    `json:"type"`
	Data string `json:"data"`
}

func (p *Proxy) resolveDoH(ctx context.Context, endpoint, host string) ([]netip.Addr, error) {
	if _, err := validateDoHURL(endpoint); err != nil {
		return nil, err
	}
	if literal, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{literal}, nil
	}

	client := p.dohClient
	if client == nil {
		client = newDoHClient()
	}

	var answers []netip.Addr
	for _, q := range []struct {
		rrType int
		isV6   bool
	}{{1, false}, {28, true}} {
		query := url.Values{}
		query.Set("name", host)
		query.Set("type", strconv.Itoa(q.rrType))
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"?"+query.Encode(), nil)
		if err != nil {
			return nil, newCodedError(egressdiag.ErrDNS, "invalid DNS request", err)
		}
		req.Header.Set("Accept", "application/dns-json")
		resp, err := client.Do(req)
		if err != nil {
			return nil, classifyTransportError(err)
		}
		body, readErr := readLimited(resp.Body, dohMaxBodyBytes)
		resp.Body.Close()
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			return nil, newCodedError(egressdiag.ErrProtocol, "DNS resolver redirect forbidden", nil)
		}
		if resp.StatusCode != http.StatusOK {
			return nil, newCodedError(egressdiag.ErrDNS, fmt.Sprintf("HTTPS DNS status %d", resp.StatusCode), nil)
		}
		if readErr != nil {
			return nil, readErr
		}
		var parsed dohResponse
		if err := json.Unmarshal(body, &parsed); err != nil {
			return nil, newCodedError(egressdiag.ErrProtocol, "invalid DNS JSON", err)
		}
		if parsed.Status == nil || *parsed.Status != 0 {
			return nil, newCodedError(egressdiag.ErrDNS, "HTTPS DNS lookup failed", nil)
		}
		for _, ans := range parsed.Answer {
			if ans.Type != q.rrType {
				continue
			}
			ip, err := netip.ParseAddr(ans.Data)
			if err != nil || ip.Zone() != "" {
				return nil, newCodedError(egressdiag.ErrValue, "invalid DNS answer IP", err)
			}
			if (q.isV6 && !ip.Is6()) || (!q.isV6 && !ip.Is4()) {
				return nil, newCodedError(egressdiag.ErrValue, "invalid DNS address family", nil)
			}
			answers = append(answers, ip)
		}
	}
	return answers, nil
}

func readLimited(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, classifyTransportError(err)
	}
	if int64(len(data)) > limit {
		return nil, newCodedError(egressdiag.ErrValue, "DNS response too large", errors.New("size limit exceeded"))
	}
	return data, nil
}
