package citools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	preflightSnapshotMaxBytes = 2 * 1024 * 1024
	preflightTimeout          = 20 * time.Second
	preflightConcurrency      = 4
)

var (
	fromLinePattern     = regexp.MustCompile(`(?m)^FROM\s+(?:--[A-Za-z0-9_-]+=\S+\s+)*(\S+)`)
	pinnedImagePattern  = regexp.MustCompile(`^[a-z0-9./:_-]+@sha256:[a-f0-9]{64}$`)
	aptSourcePattern    = regexp.MustCompile(`'deb \[(check-valid-until=no|signed-by=/usr/share/postgresql-common/pgdg/apt\.postgresql\.org\.asc)\] (https://[^ ]+) ([a-z-]+) [^']+'`)
	snapshotBasePattern = regexp.MustCompile(`^https://snapshot\.(?:ubuntu\.com/ubuntu|debian\.org/archive/(?:debian|debian-security))/[0-9]{8}T[0-9]{6}Z/$`)
)

// PreflightTarget is a single public Dockerfile input to probe.
type PreflightTarget struct {
	Kind   string `json:"kind"`
	Target string `json:"target"`
}

// PreflightCheck is the JSON result of a single probe.
type PreflightCheck struct {
	Kind   string `json:"kind"`
	Target string `json:"target"`
	OK     bool   `json:"ok"`
	Error  string `json:"error,omitempty"`
}

// PreflightReport is emitted as JSON by image-preflight.
type PreflightReport struct {
	Scope  string           `json:"scope"`
	Checks []PreflightCheck `json:"checks"`
}

// ParsePreflightInputs extracts and validates all FROM images (including FROM --platform=...)
// and APT snapshot/signed sources from a Dockerfile.
func ParsePreflightInputs(dockerfile string) ([]PreflightTarget, error) {
	fromMatches := fromLinePattern.FindAllStringSubmatch(dockerfile, -1)
	if len(fromMatches) == 0 {
		return nil, fmt.Errorf("every external FROM must be digest pinned")
	}
	var images []string
	seenImages := map[string]bool{}
	for _, m := range fromMatches {
		img := m[1]
		if !pinnedImagePattern.MatchString(img) {
			return nil, fmt.Errorf("every external FROM must be digest pinned: %q", img)
		}
		if !seenImages[img] {
			seenImages[img] = true
			images = append(images, img)
		}
	}

	sources := aptSourcePattern.FindAllStringSubmatch(dockerfile, -1)
	// Fail closed if Dockerfile source syntax changes: do not silently omit it.
	if len(sources) == 0 || len(sources) != strings.Count(dockerfile, "'deb ") {
		return nil, fmt.Errorf("unsupported or missing snapshot source declaration")
	}
	var urls []string
	seenURLs := map[string]bool{}
	for _, s := range sources {
		option, base, suite := s[1], s[2], s[3]
		if option == "check-valid-until=no" {
			if !snapshotBasePattern.MatchString(base) {
				return nil, fmt.Errorf("snapshot must be an explicit fixed HTTPS input: %q", base)
			}
		} else if base != "https://apt.postgresql.org/pub/repos/apt/" {
			return nil, fmt.Errorf("signed APT source must be an explicit fixed HTTPS input: %q", base)
		}
		u := base + "dists/" + suite + "/InRelease"
		if !seenURLs[u] {
			seenURLs[u] = true
			urls = append(urls, u)
		}
	}

	targets := make([]PreflightTarget, 0, len(images)+len(urls))
	for _, img := range images {
		targets = append(targets, PreflightTarget{Kind: "manifest", Target: img})
	}
	for _, u := range urls {
		targets = append(targets, PreflightTarget{Kind: "snapshot", Target: u})
	}
	return targets, nil
}

// Preflighter executes bounded read-only probes for Dockerfile public inputs.
type Preflighter struct {
	HTTPClient *http.Client
	ExecCmd    func(ctx context.Context, name string, args ...string) ([]byte, error)
}

func NewPreflighter() *Preflighter {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{Timeout: 5 * time.Second}).DialContext
	client := &http.Client{
		Transport: transport,
		Timeout:   15 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 3 {
				return fmt.Errorf("too many redirects")
			}
			if req.URL.Scheme != "https" {
				return fmt.Errorf("non-HTTPS redirect forbidden")
			}
			return nil
		},
	}
	return &Preflighter{
		HTTPClient: client,
		ExecCmd:    defaultExecCmd,
	}
}

func defaultExecCmd(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return nil, context.DeadlineExceeded
		}
		return nil, err
	}
	return out, nil
}

// ProbeSnapshot fetches an APT InRelease file over HTTPS and checks PGP signed metadata markers.
func (p *Preflighter) ProbeSnapshot(ctx context.Context, targetURL string) error {
	probeCtx, cancel := context.WithTimeout(ctx, preflightTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, targetURL, nil)
	if err != nil {
		return err
	}
	if req.URL.Scheme != "https" {
		return fmt.Errorf("snapshot probe requires HTTPS")
	}
	client := p.HTTPClient
	if client == nil {
		client = NewPreflighter().HTTPClient
	}
	resp, err := client.Do(req)
	if err != nil {
		if probeCtx.Err() == context.DeadlineExceeded || errors.Is(err, context.DeadlineExceeded) {
			return errors.New("probe timeout")
		}
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return errors.New("probe timeout")
		}
		return fmt.Errorf("GET failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("GET failed: HTTP %d", resp.StatusCode)
	}
	content, err := io.ReadAll(io.LimitReader(resp.Body, preflightSnapshotMaxBytes+1))
	if err != nil {
		if probeCtx.Err() == context.DeadlineExceeded {
			return errors.New("probe timeout")
		}
		return fmt.Errorf("GET read failed: %v", err)
	}
	if len(content) > preflightSnapshotMaxBytes {
		return fmt.Errorf("GET exceeded maximum release metadata size")
	}
	if !bytes.HasPrefix(content, []byte("-----BEGIN PGP SIGNED MESSAGE-----")) ||
		!bytes.Contains(content, []byte("\nSuite: ")) ||
		!bytes.Contains(content, []byte("\nSHA256:\n")) ||
		!bytes.Contains(content, []byte("-----BEGIN PGP SIGNATURE-----")) {
		return fmt.Errorf("GET did not return signed release metadata (possibly an HTML error page)")
	}
	return nil
}

// ProbeManifest checks public image manifest availability via docker buildx imagetools inspect.
func (p *Preflighter) ProbeManifest(ctx context.Context, reference string) error {
	probeCtx, cancel := context.WithTimeout(ctx, preflightTimeout)
	defer cancel()

	run := p.ExecCmd
	if run == nil {
		run = defaultExecCmd
	}
	stdout, err := run(probeCtx, "docker", "buildx", "imagetools", "inspect", "--raw", reference)
	if err != nil {
		if probeCtx.Err() == context.DeadlineExceeded || errors.Is(err, context.DeadlineExceeded) {
			return errors.New("probe timeout")
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			// Public references only; never print Docker credential/helper stderr.
			return fmt.Errorf("registry manifest read failed (exit %d)", exitErr.ExitCode())
		}
		return fmt.Errorf("registry manifest read failed")
	}
	var manifest struct {
		SchemaVersion int               `json:"schemaVersion"`
		Manifests     []json.RawMessage `json:"manifests"`
		Layers        []json.RawMessage `json:"layers"`
	}
	if err := json.Unmarshal(stdout, &manifest); err != nil {
		return fmt.Errorf("registry returned an invalid image manifest")
	}
	if manifest.SchemaVersion != 2 || (len(manifest.Manifests) == 0 && len(manifest.Layers) == 0) {
		return fmt.Errorf("registry returned an invalid image manifest")
	}
	return nil
}

// Check runs a single preflight probe and captures errors as a structured PreflightCheck.
func (p *Preflighter) Check(ctx context.Context, target PreflightTarget) PreflightCheck {
	var err error
	if target.Kind == "snapshot" {
		err = p.ProbeSnapshot(ctx, target.Target)
	} else {
		err = p.ProbeManifest(ctx, target.Target)
	}
	if err != nil {
		return PreflightCheck{Kind: target.Kind, Target: target.Target, OK: false, Error: err.Error()}
	}
	return PreflightCheck{Kind: target.Kind, Target: target.Target, OK: true}
}

// Run parses the Dockerfile and probes all inputs concurrently with bounded workers.
func (p *Preflighter) Run(ctx context.Context, dockerfile string) (PreflightReport, bool, error) {
	targets, err := ParsePreflightInputs(dockerfile)
	if err != nil {
		return PreflightReport{}, false, err
	}
	results := make([]PreflightCheck, len(targets))
	sem := make(chan struct{}, preflightConcurrency)
	var wg sync.WaitGroup
	for i, t := range targets {
		wg.Add(1)
		go func(idx int, tgt PreflightTarget) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			results[idx] = p.Check(ctx, tgt)
		}(i, t)
	}
	wg.Wait()

	allOK := true
	for _, r := range results {
		if !r.OK {
			allOK = false
			break
		}
	}
	return PreflightReport{Scope: "public input availability", Checks: results}, allOK, nil
}
