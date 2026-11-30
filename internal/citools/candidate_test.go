package citools

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestRuntimeCandidateInputDetection(t *testing.T) {
	dir := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	runGit("init", "-q")
	sources := map[string]string{
		"Dockerfile":                   "reviewed stages",
		".dockerignore":                "docs",
		"runner.sh":                    "runner",
		"go.mod":                       "module fixture",
		"go.sum":                       "",
		"controller.go":                "old controller",
		"controller_test.go":           "old controller test",
		"README.md":                    "old docs",
		"cmd/ci-helper/main.go":        "old helper",
		"internal/egress/egress.go":    "old egress",
		"internal/egress/egress_test.go": "old egress test",
		"internal/egressdiag/diag.go":  "old diag",
		"internal/cacheinit/cache.go":  "old cache",
		"internal/workspaceinit/ws.go": "old workspace",
		"internal/citools/tool.go":     "old tool",
		"cmd/ci-tools/main.go":         "old tools cli",
	}
	for rel, content := range sources {
		writeFile(rel, content)
	}
	runGit("add", ".")
	runGit("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "baseline")
	revision := runGit("rev-parse", "HEAD")

	// Controller-only, test-only, doc-only, and ci-tools-only changes MUST still allow reusing the runner image.
	writeFile("controller.go", "new controller")
	writeFile("controller_test.go", "new controller test")
	writeFile("internal/egress/egress_test.go", "new egress test")
	writeFile("internal/citools/tool.go", "new tool")
	writeFile("cmd/ci-tools/main.go", "new tools cli")
	writeFile("README.md", "new docs")
	if !UnchangedRunnerInputs(dir, revision) {
		t.Fatal("controller/test/citools/doc-only changes unexpectedly invalidated runner image")
	}

	// Any change to runner shell inputs, Dockerfile, go.mod, cmd/ci-helper/**, or internal helper packages MUST force rebuild.
	runnerInputs := []string{
		"Dockerfile",
		".dockerignore",
		"runner.sh",
		"go.mod",
		"cmd/ci-helper/main.go",
		"internal/egress/egress.go",
		"internal/egressdiag/diag.go",
		"internal/cacheinit/cache.go",
		"internal/workspaceinit/ws.go",
	}
	for _, rel := range runnerInputs {
		writeFile(rel, "changed")
		if UnchangedRunnerInputs(dir, revision) {
			t.Fatalf("changed runner input %q failed to trigger runner rebuild", rel)
		}
		writeFile(rel, sources[rel])
	}

	// Deleting a runner input must also trigger rebuild.
	if err := os.Remove(filepath.Join(dir, "runner.sh")); err != nil {
		t.Fatal(err)
	}
	if UnchangedRunnerInputs(dir, revision) {
		t.Fatal("deleted runner.sh failed to trigger runner rebuild")
	}
}

func TestVerifyRunnerImagePlatformAndProvenance(t *testing.T) {
	valid := ImageMetadata{Os: "linux", Architecture: "arm64"}
	valid.Config.Labels = map[string]string{
		"org.opencontainers.image.revision": VerifiedRunnerRevision,
		"org.opencontainers.image.source":   VerifiedRunnerSource,
	}
	if err := VerifyRunnerImage(valid); err != nil {
		t.Fatalf("valid metadata rejected: %v", err)
	}

	badArch := valid
	badArch.Architecture = "amd64"
	if err := VerifyRunnerImage(badArch); err == nil {
		t.Fatal("amd64 image accepted")
	}

	badRev := valid
	badRev.Config.Labels = map[string]string{
		"org.opencontainers.image.revision": "other",
		"org.opencontainers.image.source":   VerifiedRunnerSource,
	}
	if err := VerifyRunnerImage(badRev); err == nil {
		t.Fatal("mismatched revision accepted")
	}
}
