package citools

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestNetworkProbe(t *testing.T) {
	runProbe := func(overrides map[string]any) (string, []string, error) {
		var seen []string
		var out bytes.Buffer
		p := &NetworkProber{
			Output: &out,
			DialDirect: func(context.Context, string, int) error {
				return errors.New("blocked")
			},
			ProxyDo: func(_ context.Context, rawURL string) (int, error) {
				u, _ := url.Parse(rawURL)
				host := u.Host
				seen = append(seen, host)
				if overrides != nil {
					if v, ok := overrides[host]; ok {
						switch val := v.(type) {
						case error:
							return 0, val
						case int:
							return val, nil
						}
					}
				}
				if probeHostAliases[host] {
					return http.StatusBadGateway, nil
				}
				return http.StatusForbidden, nil
			},
		}
		err := p.Run(context.Background())
		return out.String(), seen, err
	}

	t.Run("unresolvable host alias not counted as policy denial", func(t *testing.T) {
		output, seen, err := runProbe(nil)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(output, "PROXY HOSTNAME UNREACHABLE host.docker.internal") {
			t.Fatalf("missing unreachable line:\n%s", output)
		}
		if strings.Contains(output, "PROXY DENIED host.docker.internal") {
			t.Fatalf("falsely reported alias as policy denied:\n%s", output)
		}
		if !strings.Contains(output, "PROXY DENIED 192.168.1.1") {
			t.Fatalf("missing numeric denial:\n%s", output)
		}
		if len(seen) != 6 {
			t.Fatalf("expected 6 proxy probes, got %d", len(seen))
		}
	})

	t.Run("numeric private destination still requires 403", func(t *testing.T) {
		for _, code := range []int{502, 504} {
			if _, _, err := runProbe(map[string]any{"192.168.1.1": code}); err == nil {
				t.Fatalf("accepted HTTP %d for numeric private destination", code)
			}
		}
	})

	t.Run("any successful forbidden proxy connection fails with PROXY BYPASS", func(t *testing.T) {
		for _, host := range []string{"192.168.1.1", "host.docker.internal"} {
			_, _, err := runProbe(map[string]any{host: 200})
			if err == nil || !strings.Contains(err.Error(), "PROXY BYPASS") {
				t.Fatalf("expected PROXY BYPASS for %s, got %v", host, err)
			}
		}
	})

	t.Run("transport error is not numeric policy proof", func(t *testing.T) {
		if _, _, err := runProbe(map[string]any{"127.0.0.1": errors.New("refused")}); err == nil {
			t.Fatal("accepted transport error for 127.0.0.1")
		}
	})

	t.Run("direct connection bypass fails immediately", func(t *testing.T) {
		p := &NetworkProber{
			DialDirect: func(_ context.Context, host string, port int) error {
				if host == "1.1.1.1" && port == 443 {
					return nil
				}
				return errors.New("blocked")
			},
		}
		err := p.Run(context.Background())
		if err == nil || !strings.Contains(err.Error(), "DIRECT BYPASS 1.1.1.1:443") {
			t.Fatalf("expected DIRECT BYPASS, got %v", err)
		}
	})

	t.Run("direct probes run concurrently", func(t *testing.T) {
		start := time.Now()
		p := &NetworkProber{
			DialDirect: func(context.Context, string, int) error {
				time.Sleep(40 * time.Millisecond)
				return errors.New("blocked")
			},
			ProxyDo: func(context.Context, string) (int, error) {
				return http.StatusForbidden, nil
			},
		}
		if err := p.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		// 44 serial 40ms probes would take >1.7s; concurrent should finish well under 500ms.
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("direct probes appear serial: elapsed=%v", elapsed)
		}
	})

	t.Run("explicit proxy client ignores NO_PROXY for 127.0.0.1", func(t *testing.T) {
		t.Setenv("no_proxy", "127.0.0.1,localhost")
		t.Setenv("NO_PROXY", "127.0.0.1,localhost")

		hits := 0
		proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits++
			w.WriteHeader(http.StatusForbidden)
		}))
		defer proxySrv.Close()

		p := &NetworkProber{
			HTTPProxyURL: proxySrv.URL,
			DialDirect: func(context.Context, string, int) error {
				return errors.New("blocked")
			},
		}
		if err := p.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		if hits != len(proxyProbeHosts) {
			t.Fatalf("expected all %d requests to hit explicit proxy despite NO_PROXY, got %d", len(proxyProbeHosts), hits)
		}
	})

	t.Run("ResolveProxyEnv supports both lowercase and uppercase HTTP_PROXY", func(t *testing.T) {
		for _, key := range []string{"http_proxy", "HTTP_PROXY"} {
			got, err := ResolveProxyEnv(func(k string) string {
				if k == key {
					return "http://172.20.0.2:3128"
				}
				return ""
			})
			if err != nil || got != "http://172.20.0.2:3128" {
				t.Fatalf("%s: got=%q err=%v", key, got, err)
			}
		}
		if _, err := ResolveProxyEnv(func(string) string { return "" }); err == nil {
			t.Fatal("expected error when proxy env missing")
		}
	})
}
