package citools

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"sort"
	"strings"
)

// Verified pinned runner image from a successful images workflow release; never resolve a mutable tag.
const (
	VerifiedRunnerRevision = "938c2c7d3546ce96e0f9cfd438069a1bfe9d1292"
	VerifiedRunnerImage    = "ghcr.io/creekxi2026/ci-runner-runner@sha256:61632e128e248243722a69ba043b26323b6042200c9e7615f76bac556e0aa623"
	VerifiedRunnerSource   = "https://github.com/creekxi2026/ci-runner"
)

var nonRunnerRootFiles = map[string]bool{
	"README.md":    true,
	"AGENTS.md":    true,
	"compose.yaml": true,
	".env.example": true,
	".gitignore":   true,
}

// IsRunnerInput reports whether a repository-relative path can affect the `runner` Docker target.
// Root controller *.go files, CI tooling (cmd/ci-tools, internal/citools), tests, and docs are excluded.
// Dockerfile, .dockerignore, go.mod/go.sum, root shell scripts, cmd/ci-helper/**, and all non-test
// packages under internal/** (except internal/citools/**) MUST trigger a runner rebuild.
func IsRunnerInput(path string) bool {
	if path == "" {
		return false
	}
	if strings.HasSuffix(path, "_test.go") {
		return false
	}
	if !strings.Contains(path, "/") {
		if strings.HasSuffix(path, ".go") || nonRunnerRootFiles[path] {
			return false
		}
		return true
	}
	if strings.HasPrefix(path, "cmd/ci-helper/") {
		return true
	}
	if strings.HasPrefix(path, "internal/") && !strings.HasPrefix(path, "internal/citools/") {
		return true
	}
	return false
}

// UnchangedRunnerInputs reports whether every runner image input in repoDir is identical to revision.
// Any error (missing commit, changed Dockerfile, added/deleted/modified runner input) fails closed (false).
func UnchangedRunnerInputs(repoDir, revision string) bool {
	gitCmd := func(args ...string) ([]byte, error) {
		cmd := exec.Command("git", args...)
		if repoDir != "" {
			cmd.Dir = repoDir
		}
		return cmd.Output()
	}

	if _, err := gitCmd("diff", "--quiet", revision, "--", "Dockerfile"); err != nil {
		return false
	}

	oldRaw, err := gitCmd("ls-tree", "-r", "-z", revision)
	if err != nil {
		return false
	}
	curRaw, err := gitCmd("ls-files", "-z")
	if err != nil {
		return false
	}

	inputSet := map[string]bool{}
	for _, entry := range bytes.Split(oldRaw, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		meta, pathBytes, ok := bytes.Cut(entry, []byte{'\t'})
		if !ok {
			continue
		}
		fields := strings.Fields(string(meta))
		if len(fields) >= 2 && fields[1] == "blob" {
			p := string(pathBytes)
			if IsRunnerInput(p) {
				inputSet[p] = true
			}
		}
	}
	for _, entry := range bytes.Split(curRaw, []byte{0}) {
		p := string(entry)
		if IsRunnerInput(p) {
			inputSet[p] = true
		}
	}

	inputs := make([]string, 0, len(inputSet))
	for p := range inputSet {
		inputs = append(inputs, p)
	}
	sort.Strings(inputs)
	if len(inputs) == 0 {
		return false
	}

	args := append([]string{"diff", "--quiet", revision, "--"}, inputs...)
	if _, err := gitCmd(args...); err != nil {
		return false
	}
	return true
}

// ImageMetadata is the subset of `docker image inspect` verified before reusing a cached runner digest.
type ImageMetadata struct {
	Os           string `json:"Os"`
	Architecture string `json:"Architecture"`
	Config       struct {
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
}

// VerifyRunnerImage enforces linux/arm64 platform and pinned OCI revision/source labels.
func VerifyRunnerImage(meta ImageMetadata) error {
	labels := meta.Config.Labels
	if meta.Os != "linux" ||
		meta.Architecture != "arm64" ||
		labels["org.opencontainers.image.revision"] != VerifiedRunnerRevision ||
		labels["org.opencontainers.image.source"] != VerifiedRunnerSource {
		return fmt.Errorf("verified runner image platform/provenance mismatch")
	}
	return nil
}

// SelectOrBuildRunnerCandidate reuses VerifiedRunnerImage when runner inputs are unchanged and
// the verified image can be pulled, otherwise performs a full `docker build --target runner`.
func SelectOrBuildRunnerCandidate(repoDir, sourceRevision string, stdout, stderr io.Writer) error {
	runVisible := func(name string, args ...string) error {
		cmd := exec.Command(name, args...)
		if repoDir != "" {
			cmd.Dir = repoDir
		}
		cmd.Stdout = stdout
		cmd.Stderr = stderr
		return cmd.Run()
	}

	if UnchangedRunnerInputs(repoDir, VerifiedRunnerRevision) {
		fmt.Fprintln(stdout, "Runner inputs unchanged; reusing verified digest. All runtime tests still execute.")
		if err := runVisible("docker", "pull", VerifiedRunnerImage); err == nil {
			inspect := exec.Command("docker", "image", "inspect", VerifiedRunnerImage)
			if repoDir != "" {
				inspect.Dir = repoDir
			}
			raw, err := inspect.Output()
			if err != nil {
				return err
			}
			var list []ImageMetadata
			if err := json.Unmarshal(raw, &list); err != nil || len(list) == 0 {
				return fmt.Errorf("invalid docker image inspect output")
			}
			if err := VerifyRunnerImage(list[0]); err != nil {
				return err
			}
			return runVisible("docker", "tag", VerifiedRunnerImage, "runtime-candidate:review")
		}
		fmt.Fprintln(stdout, "Verified image unavailable; performing full candidate build.")
	} else {
		fmt.Fprintln(stdout, "Runner inputs changed; performing full candidate build.")
	}
	return runVisible("docker", "build", "--target", "runner",
		"--build-arg", "SOURCE_REVISION="+sourceRevision,
		"-t", "runtime-candidate:review", ".")
}
