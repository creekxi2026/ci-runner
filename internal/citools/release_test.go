package citools

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestReleaseEnvironment(t *testing.T) {
	rawTemplate, err := os.ReadFile(filepath.Join("..", "..", ".env.example"))
	if err != nil {
		t.Fatal(err)
	}
	template := string(rawTemplate)
	rev := strings.Repeat("c", 40)

	t.Run("complete pair is digest pinned", func(t *testing.T) {
		meta := map[string]any{
			"controller": map[string]any{"containerimage.digest": "sha256:" + strings.Repeat("a", 64)},
			"runner":     map[string]any{"containerimage.digest": "sha256:" + strings.Repeat("b", 64)},
		}
		result, err := RenderReleaseEnv(template, "creekxi2026/ci-runner", rev, meta)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(result, "CONTROLLER_IMAGE=ghcr.io/creekxi2026/ci-runner-controller@sha256:"+strings.Repeat("a", 64)) {
			t.Fatalf("missing pinned controller ref:\n%s", result)
		}
		if !strings.Contains(result, "RUNNER_IMAGE=ghcr.io/creekxi2026/ci-runner-runner@sha256:"+strings.Repeat("b", 64)) {
			t.Fatalf("missing pinned runner ref:\n%s", result)
		}
		if strings.Contains(result, ":controller\n") {
			t.Fatal("mutable tag left in env")
		}
		if !strings.Contains(result, "IMAGE_REVISION="+rev) {
			t.Fatal("missing IMAGE_REVISION")
		}
		if strings.Contains(result, "POSTGRES_IMAGE=") {
			t.Fatal("unexpected POSTGRES_IMAGE")
		}
	})

	t.Run("partial publication cannot produce deployment", func(t *testing.T) {
		meta := map[string]any{
			"controller": map[string]any{"containerimage.digest": "sha256:" + strings.Repeat("a", 64)},
		}
		if _, err := RenderReleaseEnv(template, "creekxi2026/ci-runner", rev, meta); err == nil {
			t.Fatal("expected error for missing runner digest")
		}
	})

	t.Run("invalid digest or revision fails closed", func(t *testing.T) {
		cases := []struct{ rev, digest string }{
			{"main", "sha256:" + strings.Repeat("a", 64)},
			{rev, "latest"},
			{rev, "sha256:" + strings.Repeat("a", 63)},
		}
		for _, tc := range cases {
			meta := map[string]any{
				"controller": map[string]any{"containerimage.digest": tc.digest},
				"runner":     map[string]any{"containerimage.digest": tc.digest},
			}
			if _, err := RenderReleaseEnv(template, "creekxi2026/ci-runner", tc.rev, meta); err == nil {
				t.Fatalf("accepted invalid case %+v", tc)
			}
		}
	})
}

func TestLatestPromotion(t *testing.T) {
	validDigest := "sha256:" + strings.Repeat("a", 64)
	validRev := strings.Repeat("c", 40)

	t.Run("invalid input never starts any promotion", func(t *testing.T) {
		validMeta := func() map[string]any {
			return map[string]any{
				"controller": map[string]any{"containerimage.digest": validDigest},
				"runner":     map[string]any{"containerimage.digest": validDigest},
			}
		}
		type badCase struct {
			repo string
			rev  string
			meta map[string]any
		}
		cases := []badCase{
			{"OWNER/repo", validRev, validMeta()},
			{"owner/repo", "main", validMeta()},
		}
		for _, target := range ReleaseTargets {
			for _, bad := range []any{
				nil,
				map[string]any{},
				[]any{},
				"not an object",
				map[string]any{"containerimage.digest": nil},
				map[string]any{"containerimage.digest": 123},
				map[string]any{"containerimage.digest": "latest"},
				map[string]any{"containerimage.digest": "sha256:" + strings.Repeat("a", 63)},
			} {
				m := validMeta()
				if bad == nil {
					delete(m, target)
				} else {
					m[target] = bad
				}
				cases = append(cases, badCase{"owner/repo", validRev, m})
			}
		}
		for i, tc := range cases {
			var calls [][]string
			err := PromoteLatest(tc.repo, tc.rev, tc.meta, func(args ...string) error {
				calls = append(calls, args)
				return nil
			})
			if err == nil {
				t.Fatalf("case %d: expected error", i)
			}
			if len(calls) != 0 {
				t.Fatalf("case %d: started promotion despite invalid input: %v", i, calls)
			}
		}
	})

	t.Run("promotes only latest from two role digests", func(t *testing.T) {
		meta := map[string]any{
			"controller": map[string]any{"containerimage.digest": "sha256:" + strings.Repeat("a", 64)},
			"runner":     map[string]any{"containerimage.digest": "sha256:" + strings.Repeat("b", 64)},
		}
		var calls [][]string
		err := PromoteLatest("creekxi2026/ci-runner", validRev, meta, func(args ...string) error {
			calls = append(calls, args)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		expected := [][]string{
			{"docker", "buildx", "imagetools", "create", "--prefer-index=false", "--tag", "ghcr.io/creekxi2026/ci-runner-controller:latest", "ghcr.io/creekxi2026/ci-runner-controller@sha256:" + strings.Repeat("a", 64)},
			{"docker", "buildx", "imagetools", "create", "--prefer-index=false", "--tag", "ghcr.io/creekxi2026/ci-runner-runner:latest", "ghcr.io/creekxi2026/ci-runner-runner@sha256:" + strings.Repeat("b", 64)},
		}
		if !reflect.DeepEqual(calls, expected) {
			t.Fatalf("calls=%v\nwant=%v", calls, expected)
		}
	})
}
