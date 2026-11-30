package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/creekxi2026/ci-runner/internal/citools"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: ci-tools <image-preflight|runtime-candidate|release-env|promote-latest|network-probe> [args...]")
		os.Exit(2)
	}
	sub := os.Args[1]
	args := os.Args[2:]

	var err error
	switch sub {
	case "image-preflight":
		err = runImagePreflight(args)
	case "runtime-candidate":
		err = runRuntimeCandidate(args)
	case "release-env":
		err = runReleaseEnv(args)
	case "promote-latest":
		err = runPromoteLatest(args)
	case "network-probe":
		err = runNetworkProbe(args)
	default:
		fmt.Fprintf(os.Stderr, "unknown ci-tools subcommand: %s\n", sub)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func runImagePreflight(args []string) error {
	fs := flag.NewFlagSet("image-preflight", flag.ContinueOnError)
	dockerfilePath := fs.String("dockerfile", "Dockerfile", "path to Dockerfile")
	if err := fs.Parse(args); err != nil {
		return err
	}
	raw, err := os.ReadFile(*dockerfilePath)
	if err != nil {
		return err
	}
	report, ok, err := citools.NewPreflighter().Run(context.Background(), string(raw))
	if err != nil {
		return err
	}
	encoded, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(encoded))
	if !ok {
		return fmt.Errorf("image preflight checks failed")
	}
	return nil
}

func runRuntimeCandidate(args []string) error {
	fs := flag.NewFlagSet("runtime-candidate", flag.ContinueOnError)
	sourceRev := fs.String("source-revision", "", "source git revision for candidate build")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *sourceRev == "" {
		return fmt.Errorf("--source-revision is required")
	}
	return citools.SelectOrBuildRunnerCandidate("", *sourceRev, os.Stdout, os.Stderr)
}

func runReleaseEnv(args []string) error {
	fs := flag.NewFlagSet("release-env", flag.ContinueOnError)
	templatePath := fs.String("template", ".env.example", "path to .env.example template")
	if err := fs.Parse(args); err != nil {
		return err
	}
	pos := fs.Args()
	if len(pos) != 3 {
		return fmt.Errorf("usage: ci-tools release-env <repository> <revision> <directory>")
	}
	repository, revision, dir := pos[0], pos[1], pos[2]
	metadata, err := citools.LoadReleaseMetadata(dir)
	if err != nil {
		return err
	}
	tmpl, err := os.ReadFile(*templatePath)
	if err != nil {
		return err
	}
	result, err := citools.RenderReleaseEnv(string(tmpl), repository, revision, metadata)
	if err != nil {
		return err
	}
	// No partial environment file is produced on validation failure.
	return os.WriteFile(filepath.Join(dir, "env.txt"), []byte(result), 0o644)
}

func runPromoteLatest(args []string) error {
	fs := flag.NewFlagSet("promote-latest", flag.ContinueOnError)
	if err := fs.Parse(args); err != nil {
		return err
	}
	pos := fs.Args()
	if len(pos) != 3 {
		return fmt.Errorf("usage: ci-tools promote-latest <repository> <revision> <directory>")
	}
	repository, revision, dir := pos[0], pos[1], pos[2]
	metadata, err := citools.LoadReleaseMetadata(dir)
	if err != nil {
		return err
	}
	return citools.PromoteLatest(repository, revision, metadata, nil)
}

func runNetworkProbe(args []string) error {
	fs := flag.NewFlagSet("network-probe", flag.ContinueOnError)
	if err := fs.Parse(args); err != nil {
		return err
	}
	proxyURL, err := citools.ResolveProxyEnv(os.Getenv)
	if err != nil {
		return err
	}
	prober := &citools.NetworkProber{
		HTTPProxyURL: proxyURL,
		Output:       os.Stdout,
	}
	return prober.Run(context.Background())
}
