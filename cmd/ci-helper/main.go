package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"github.com/creekxi2026/ci-runner/internal/cacheinit"
	"github.com/creekxi2026/ci-runner/internal/egress"
	"github.com/creekxi2026/ci-runner/internal/workspaceinit"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: ci-helper <egress|cache-init|workspace-init> [args...]")
		os.Exit(2)
	}
	sub := os.Args[1]
	args := os.Args[2:]

	var err error
	switch sub {
	case "egress":
		err = runEgress(args)
	case "cache-init":
		err = runCacheInit(args)
	case "workspace-init":
		err = runWorkspaceInit(args)
	default:
		fmt.Fprintf(os.Stderr, "unknown ci-helper subcommand: %s\n", sub)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func runEgress(args []string) error {
	fs := flag.NewFlagSet("egress", flag.ContinueOnError)
	addr := fs.String("listen", egress.DefaultListenAddr, "listen address")
	if err := fs.Parse(args); err != nil {
		return err
	}
	proxy := egress.NewFromEnv()
	return proxy.ListenAndServe(*addr)
}

func runCacheInit(args []string) error {
	fs := flag.NewFlagSet("cache-init", flag.ContinueOnError)
	volumeRoot := fs.String("volume-root", "", "path to cache volume root")
	prune := fs.Bool("prune", false, "prune stale and oversized cache entries")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *volumeRoot == "" {
		return fmt.Errorf("--volume-root is required")
	}
	return cacheinit.InitializeVolume(*volumeRoot, cacheinit.Options{
		UID:   cacheinit.DefaultUID,
		GID:   cacheinit.DefaultGID,
		Prune: *prune,
	})
}

func runWorkspaceInit(args []string) error {
	top := flag.NewFlagSet("workspace-init", flag.ContinueOnError)
	templates := top.String("templates", workspaceinit.DefaultTemplatesDir, "templates root directory")
	if err := top.Parse(args); err != nil {
		return err
	}
	rest := top.Args()
	if len(rest) == 0 || rest[0] != "prepare" {
		return fmt.Errorf("usage: ci-helper workspace-init [--templates DIR] prepare --image-id SHA256 [flags]")
	}
	prep := flag.NewFlagSet("workspace-init prepare", flag.ContinueOnError)
	imageID := prep.String("image-id", "", "64-char hex runner image SHA256 identity")
	home := prep.String("home", workspaceinit.DefaultHomeDir, "job home directory")
	runnerSource := prep.String("runner-source", workspaceinit.DefaultRunnerSource, "immutable runner source directory")
	requireReflink := prep.Bool("require-reflink", false, "fail if filesystem does not support FICLONE")
	templatesOverride := prep.String("templates", "", "templates root directory")
	if err := prep.Parse(rest[1:]); err != nil {
		return err
	}
	if *imageID == "" {
		return fmt.Errorf("--image-id is required")
	}
	tplDir := *templates
	if *templatesOverride != "" {
		tplDir = *templatesOverride
	}
	counts, err := workspaceinit.RunPreparedCLI(workspaceinit.PrepareOptions{
		TemplatesDir:   tplDir,
		ImageID:        *imageID,
		HomeDir:        *home,
		RunnerSource:   *runnerSource,
		RequireReflink: *requireReflink,
	})
	if err != nil {
		return err
	}
	out := map[string]any{
		"prepared":     true,
		"cloned_bytes": counts.ClonedBytes,
		"copied_bytes": counts.CopiedBytes,
	}
	return json.NewEncoder(os.Stdout).Encode(out)
}
