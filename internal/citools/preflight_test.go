package citools

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const signedRelease = "-----BEGIN PGP SIGNED MESSAGE-----\nHash: SHA256\n\nSuite: noble\nSHA256:\n abc 3 file\n-----BEGIN PGP SIGNATURE-----\n"

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func preflightHTTPClient(status int, body string) *http.Client {
	return &http.Client{
		Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method != http.MethodGet {
				return nil, errors.New("expected GET")
			}
			return &http.Response{
				StatusCode: status,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		}),
	}
}

func TestImagePreflightProbes(t *testing.T) {
	t.Run("GET failure rejected even if body looks valid", func(t *testing.T) {
		p := &Preflighter{HTTPClient: preflightHTTPClient(503, signedRelease)}
		res := p.Check(context.Background(), PreflightTarget{Kind: "snapshot", Target: "https://example.org/InRelease"})
		if res.OK {
			t.Fatal("expected failure on HTTP 503")
		}
	})

	t.Run("HTML 200 is not availability", func(t *testing.T) {
		p := &Preflighter{HTTPClient: preflightHTTPClient(200, "<html>proxy error</html>")}
		res := p.Check(context.Background(), PreflightTarget{Kind: "snapshot", Target: "https://example.org/InRelease"})
		if res.OK {
			t.Fatal("expected HTML 200 rejection")
		}
	})

	t.Run("signed metadata passes", func(t *testing.T) {
		p := &Preflighter{HTTPClient: preflightHTTPClient(200, signedRelease)}
		res := p.Check(context.Background(), PreflightTarget{Kind: "snapshot", Target: "https://example.org/InRelease"})
		if !res.OK {
			t.Fatalf("expected success, got error: %s", res.Error)
		}
	})

	t.Run("timeout fails closed", func(t *testing.T) {
		p := &Preflighter{
			ExecCmd: func(context.Context, string, ...string) ([]byte, error) {
				return nil, context.DeadlineExceeded
			},
		}
		res := p.Check(context.Background(), PreflightTarget{Kind: "manifest", Target: "image"})
		if res.OK || res.Error != "probe timeout" {
			t.Fatalf("expected probe timeout, got %+v", res)
		}
	})

	t.Run("invalid manifest rejected", func(t *testing.T) {
		for _, content := range []string{"{}", "[]", "null", "<html>error</html>"} {
			p := &Preflighter{
				ExecCmd: func(context.Context, string, ...string) ([]byte, error) {
					return []byte(content), nil
				},
			}
			res := p.Check(context.Background(), PreflightTarget{Kind: "manifest", Target: "image"})
			if res.OK {
				t.Fatalf("accepted invalid manifest %q", content)
			}
		}
	})

	t.Run("valid manifest passes", func(t *testing.T) {
		p := &Preflighter{
			ExecCmd: func(context.Context, string, ...string) ([]byte, error) {
				return []byte(`{"schemaVersion":2,"manifests":[{"digest":"sha256:abc"}]}`), nil
			},
		}
		res := p.Check(context.Background(), PreflightTarget{Kind: "manifest", Target: "image"})
		if !res.OK {
			t.Fatalf("expected valid manifest to pass: %+v", res)
		}
	})
}

func TestParsePreflightInputs(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	dockerfile := string(raw)

	t.Run("current Dockerfile includes each snapshot and base", func(t *testing.T) {
		targets, err := ParsePreflightInputs(dockerfile)
		if err != nil {
			t.Fatal(err)
		}
		manifests, snapshots := 0, 0
		hasSecurity, hasPGDG := false, false
		for _, tgt := range targets {
			if tgt.Kind == "manifest" {
				manifests++
			}
			if tgt.Kind == "snapshot" {
				snapshots++
				if strings.Contains(tgt.Target, "/dists/noble-security/InRelease") {
					hasSecurity = true
				}
				if strings.Contains(tgt.Target, "/dists/noble-pgdg/InRelease") {
					hasPGDG = true
				}
			}
		}
		if manifests != 4 || snapshots != 4 || !hasSecurity || !hasPGDG {
			t.Fatalf("unexpected targets: manifests=%d snapshots=%d sec=%v pgdg=%v", manifests, snapshots, hasSecurity, hasPGDG)
		}
	})

	t.Run("supports FROM --platform flag", func(t *testing.T) {
		withPlatform := strings.Replace(dockerfile, "FROM ubuntu:24.04@", "FROM --platform=linux/arm64 ubuntu:24.04@", 1)
		targets, err := ParsePreflightInputs(withPlatform)
		if err != nil {
			t.Fatalf("failed on FROM --platform: %v", err)
		}
		manifests := 0
		for _, tgt := range targets {
			if tgt.Kind == "manifest" {
				manifests++
			}
		}
		if manifests != 4 {
			t.Fatalf("expected 4 manifests with --platform, got %d", manifests)
		}
	})

	t.Run("unpinned and unrecognized sources rejected", func(t *testing.T) {
		badCases := []string{
			strings.Replace(dockerfile, "@sha256:", "@sha512:", 1),
			strings.ReplaceAll(dockerfile, "https://ports.ubuntu.com", "https://private.example"),
			strings.ReplaceAll(dockerfile, "https://apt.postgresql.org", "https://private.example"),
			strings.Replace(dockerfile, "signed-by=/usr/share/keyrings/ubuntu-archive-keyring.gpg", "trusted=yes", 1),
		}
		for i, bad := range badCases {
			if _, err := ParsePreflightInputs(bad); err == nil {
				t.Fatalf("case %d: accepted invalid Dockerfile", i)
			}
		}
	})
}
