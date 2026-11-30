package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func readRepoFile(t *testing.T, rel string) string {
	t.Helper()
	raw, err := os.ReadFile(rel)
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(raw)
}

func TestFirewallContract(t *testing.T) {
	t.Run("allows only proxy port 3128", func(t *testing.T) {
		binDir := t.TempDir()
		for _, name := range []string{"iptables", "ip6tables"} {
			p := filepath.Join(binDir, name)
			if err := os.WriteFile(p, []byte("#!/bin/sh\nprintf \"%s \" \"$@\"; printf \"\\n\"\n"), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.Command("/bin/sh", "firewall.sh", "192.168.100.2")
		cmd.Env = append(os.Environ(), "PATH="+binDir)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("firewall.sh failed: %v\n%s", err, out)
		}
		text := string(out)
		if !strings.Contains(text, "--dport 3128") {
			t.Fatalf("missing proxy port rule:\n%s", text)
		}
		if strings.Contains(text, "--dport 5432") {
			t.Fatalf("unexpected postgres port rule:\n%s", text)
		}
	})

	t.Run("namespace firewall denies unsolicited input", func(t *testing.T) {
		text := readRepoFile(t, "firewall.sh")
		if !strings.Contains(text, `"$cmd" -P INPUT DROP`) ||
			!strings.Contains(text, `"$cmd" -A INPUT -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT`) {
			t.Fatal("firewall.sh missing default-deny INPUT rules")
		}
	})
}

func TestGoProxyDefaultsContract(t *testing.T) {
	dockerfile := readRepoFile(t, "Dockerfile")
	parts := strings.SplitN(dockerfile, " AS runner\n", 2)
	if len(parts) != 2 {
		t.Fatal("runner stage not found in Dockerfile")
	}
	if !strings.Contains(parts[1], "ENV GOPROXY=https://goproxy.cn GOSUMDB=sum.golang.org") {
		t.Fatal("runner stage missing Go proxy defaults")
	}

	smoke := readRepoFile(t, ".github/workflows/smoke.yml")
	if strings.Contains(smoke, "GOPROXY:") || strings.Contains(smoke, "GOSUMDB:") {
		t.Fatal("smoke workflow overrides image Go proxy defaults")
	}
	if !strings.Contains(smoke, "go env GOPROXY GOSUMDB") {
		t.Fatal("smoke workflow missing go env GOPROXY GOSUMDB verification")
	}
}

func TestPublicConnectivityProbeContract(t *testing.T) {
	smoke := readRepoFile(t, ".github/workflows/smoke.yml")
	if strings.Contains(smoke, "https://api.github.com/zen") {
		t.Fatal("smoke probe depends on rate-limited API endpoint")
	}
	if !strings.Contains(smoke, "curl -fsS --max-time 30 https://github.com/robots.txt -o /dev/null") {
		t.Fatal("smoke probe missing fail-closed public HTTPS check")
	}
	if !strings.Contains(smoke, "python3 --version") {
		t.Fatal("smoke workflow must preserve python3 toolchain check for downstream repos")
	}
}

func TestImageToolcacheContract(t *testing.T) {
	dir := t.TempDir()
	// Normalize macOS /var -> /private/var symlink so EvalSymlinks comparisons match on both macOS and Linux.
	normDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	cacheDir := filepath.Join(normDir, "cache")
	goDir := filepath.Join(normDir, "image-go")
	nodeDir := filepath.Join(normDir, "image-node")
	for _, d := range []string{goDir, nodeDir} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		cmd := exec.Command("sh", "toolcache-init.sh", cacheDir, goDir, nodeDir)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("toolcache-init.sh failed: %v\n%s", err, out)
		}
	}
	for _, tc := range []struct {
		name, version, target string
	}{
		{"go", "1.27.4", goDir},
		{"node", "26.13.1", nodeDir},
	} {
		entry := filepath.Join(cacheDir, tc.name, tc.version, "arm64")
		st, err := os.Lstat(entry)
		if err != nil || st.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("%s entry is not a symlink: err=%v", tc.name, err)
		}
		resolved, err := filepath.EvalSymlinks(entry)
		if err != nil || resolved != tc.target {
			t.Fatalf("%s symlink resolved to %q, want %q (err=%v)", tc.name, resolved, tc.target, err)
		}
		if st, err := os.Stat(filepath.Join(cacheDir, tc.name, tc.version, "arm64.complete")); err != nil || !st.Mode().IsRegular() {
			t.Fatalf("%s arm64.complete missing", tc.name)
		}
	}
}

func TestImageAndControllerOptInWiringContract(t *testing.T) {
	dockerfile := readRepoFile(t, "Dockerfile")
	if !strings.Contains(dockerfile, "COPY --from=build /ci-helper /opt/ci/ci-helper") {
		t.Fatal("Dockerfile must install /opt/ci/ci-helper into runner image")
	}
	for _, pkg := range []string{"python3", "python3-venv", "python3-pip"} {
		if !strings.Contains(dockerfile, pkg) {
			t.Fatalf("Dockerfile runner stage must keep generic %s toolchain", pkg)
		}
	}
	controller := readRepoFile(t, "controller.go")
	if !strings.Contains(controller, "f.prepareDependencyCache(ctx, name, h, env)") ||
		!strings.Contains(controller, `os.Getenv("DEPENDENCY_CACHE_MODE")`) {
		t.Fatal("controller.go missing dependency cache wiring")
	}
	compose := readRepoFile(t, "compose.yaml")
	for _, snippet := range []string{
		"DEPENDENCY_CACHE_MODE: ${DEPENDENCY_CACHE_MODE:-off}",
		"DEPENDENCY_CACHE_VOLUME:",
		"DEPENDENCY_CACHE_TRUST_LANE:",
	} {
		if !strings.Contains(compose, snippet) {
			t.Fatalf("compose.yaml missing %q", snippet)
		}
	}
	if !strings.Contains(readRepoFile(t, "cache.go"), "npm_config_cache=/home/runner/.npm") {
		t.Fatal("cache.go missing npm_config_cache env")
	}
	if !strings.Contains(readRepoFile(t, "runner.sh"), ". /opt/ci/cache-env.sh") {
		t.Fatal("runner.sh missing cache-env.sh sourcing")
	}
}

func TestPublicationPolicyContract(t *testing.T) {
	workflow := readRepoFile(t, ".github/workflows/images.yml")
	builder := strings.Index(workflow, "docker buildx create --driver docker-container --use")
	loopIdx := strings.Index(workflow, "for target in controller runner; do")
	if builder < 0 || builder >= loopIdx {
		t.Fatal("digest-only pushes require docker-container buildx driver before build loop")
	}
	if !strings.Contains(workflow, "concurrency:\n  group: ghcr-publication\n  cancel-in-progress: false") {
		t.Fatal("images.yml missing serialized concurrency group")
	}
	afterLoop := workflow[loopIdx:]
	candidate, _, ok := strings.Cut(afterLoop, "done")
	if !ok {
		t.Fatal("images.yml build loop missing done")
	}
	for _, required := range []string{
		`--output "type=image,name=ghcr.io/$GITHUB_REPOSITORY-$target,push-by-digest=true,name-canonical=true,push=true"`,
		`--platform linux/arm64 --provenance=false`,
		`--label org.opencontainers.image.revision="$GITHUB_SHA"`,
	} {
		if !strings.Contains(candidate, required) {
			t.Fatalf("candidate build missing %q", required)
		}
	}
	for _, forbidden := range []string{"--tag", "--push"} {
		if strings.Contains(candidate, forbidden) {
			t.Fatalf("candidate build contains forbidden flag %q", forbidden)
		}
	}
	for _, forbidden := range []string{"$GITHUB_RUN_ID", "$GITHUB_RUN_ATTEMPT", ":$target-", ":latest"} {
		if strings.Contains(workflow, forbidden) {
			t.Fatalf("images.yml contains forbidden token %q", forbidden)
		}
	}
	promotion := strings.Index(workflow, `go run ./cmd/ci-tools promote-latest "$GITHUB_REPOSITORY" "$GITHUB_SHA" deployment`)
	environment := strings.Index(workflow, `go run ./cmd/ci-tools release-env "$GITHUB_REPOSITORY" "$GITHUB_SHA" deployment`)
	artifact := strings.Index(workflow, "uses: actions/upload-artifact@")
	if promotion < 0 || environment < 0 || artifact < 0 || !(promotion < environment && environment < artifact) {
		t.Fatalf("invalid publication ordering: promotion=%d env=%d artifact=%d", promotion, environment, artifact)
	}
}
