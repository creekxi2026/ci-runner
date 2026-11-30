package citools

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

var (
	ReleaseTargets    = []string{"controller", "runner"}
	repositoryPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]*/[a-z0-9][a-z0-9_.-]*$`)
	revisionPattern   = regexp.MustCompile(`^[0-9a-f]{40}$`)
	digestPattern     = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// ImageRefs validates repository, revision, and buildx metadata for every release target
// before returning digest-pinned ghcr.io image references.
func ImageRefs(repository, revision string, metadata map[string]any) (map[string]string, error) {
	if !repositoryPattern.MatchString(repository) {
		return nil, fmt.Errorf("invalid lowercase registry repository")
	}
	if !revisionPattern.MatchString(revision) {
		return nil, fmt.Errorf("release requires a full source revision")
	}
	refs := make(map[string]string, len(ReleaseTargets))
	for _, target := range ReleaseTargets {
		entryRaw, ok := metadata[target]
		if !ok {
			return nil, fmt.Errorf("missing or invalid %s publication digest", target)
		}
		entry, ok := entryRaw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("missing or invalid %s publication digest", target)
		}
		digest, ok := entry["containerimage.digest"].(string)
		if !ok || !digestPattern.MatchString(digest) {
			return nil, fmt.Errorf("missing or invalid %s publication digest", target)
		}
		refs[target] = fmt.Sprintf("ghcr.io/%s-%s@%s", repository, target, digest)
	}
	return refs, nil
}

// LoadReleaseMetadata reads <dir>/controller.json and <dir>/runner.json into a metadata map.
func LoadReleaseMetadata(dir string) (map[string]any, error) {
	metadata := make(map[string]any, len(ReleaseTargets))
	for _, target := range ReleaseTargets {
		raw, err := os.ReadFile(filepath.Join(dir, target+".json"))
		if err != nil {
			return nil, err
		}
		var parsed any
		if err := json.Unmarshal(raw, &parsed); err != nil {
			return nil, err
		}
		metadata[target] = parsed
	}
	return metadata, nil
}

// RenderReleaseEnv substitutes CONTROLLER_IMAGE, RUNNER_IMAGE, and IMAGE_REVISION in template.
func RenderReleaseEnv(template, repository, revision string, metadata map[string]any) (string, error) {
	refs, err := ImageRefs(repository, revision, metadata)
	if err != nil {
		return "", err
	}
	replacements := map[string]string{
		"CONTROLLER_IMAGE": refs["controller"],
		"RUNNER_IMAGE":     refs["runner"],
		"IMAGE_REVISION":   revision,
	}
	trimmed := strings.TrimSuffix(template, "\n")
	lines := strings.Split(trimmed, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		key, _, _ := strings.Cut(line, "=")
		if val, ok := replacements[key]; ok {
			out = append(out, key+"="+val)
		} else {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n") + "\n", nil
}

// PromoteLatest validates the full target set first, then tags each digest as :latest.
func PromoteLatest(repository, revision string, metadata map[string]any, run func(args ...string) error) error {
	refs, err := ImageRefs(repository, revision, metadata)
	if err != nil {
		return err
	}
	if run == nil {
		run = func(args ...string) error {
			cmd := exec.Command(args[0], args[1:]...)
			cmd.Stdout = os.Stdout
			cmd.Stderr = os.Stderr
			return cmd.Run()
		}
	}
	for _, target := range ReleaseTargets {
		source := refs[target]
		pkg, _, _ := strings.Cut(source, "@")
		if err := run("docker", "buildx", "imagetools", "create", "--prefer-index=false", "--tag", pkg+":latest", source); err != nil {
			return err
		}
	}
	return nil
}
