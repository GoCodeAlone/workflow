package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"github.com/GoCodeAlone/workflow/config"
)

// runBuildImage implements `wfctl build image`.
// For each CIContainerTarget:
//   - external:true  — resolve tag from source, skip local build
//   - method:ko      — invoke `ko build`
//   - method:dockerfile (default) — invoke `docker build` via BuildKit
func runBuildImage(args []string) error {
	return runBuildImageWithOutput(args, os.Stdout)
}

func runBuildImageWithOutput(args []string, out io.Writer) error {
	return runBuildImageWithRunner(args, out, (*exec.Cmd).Run)
}

// The runner is invocation-local; tests never need a Docker executable.
func runBuildImageWithRunner(args []string, out io.Writer, run func(*exec.Cmd) error) error {
	fs := flag.NewFlagSet("build image", flag.ContinueOnError)
	cfgPath := fs.String("config", "", "Config file")
	dryRun := fs.Bool("dry-run", false, "Print planned actions without executing")
	tagOverride := fs.String("tag", "", "Override image tag for all containers")
	only := fs.String("only", "", "Build only containers matching this name (comma-separated)")
	skip := fs.String("skip", "", "Skip containers matching this name (comma-separated)")
	metadataDir := fs.String("metadata-dir", "", "Fresh directory outside the build context for Buildx metadata")
	pushImages := fs.Bool("push", false, "Push images directly via buildx (hardened mode: adds --push to buildx; non-hardened: no effect, separate push step handles it)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	filter := buildOpts{only: splitCSV(*only), skip: splitCSV(*skip)}

	if os.Getenv("WFCTL_BUILD_DRY_RUN") == "1" {
		*dryRun = true
	}

	if *cfgPath == "" {
		for _, c := range []string{"workflow.yaml", "app.yaml", "ci.yaml"} {
			if _, err := os.Stat(c); err == nil {
				*cfgPath = c
				break
			}
		}
	}
	if *cfgPath == "" {
		return fmt.Errorf("wfctl build image: no config file found")
	}

	cfg, err := config.LoadFromFile(*cfgPath)
	if err != nil {
		return fmt.Errorf("wfctl build image: load: %w", err)
	}
	var metadata *buildMetadataSession
	if *metadataDir != "" {
		if err := validateBuildMetadataTargets(cfg, filter); err != nil {
			return err
		}
		metadata, err = newBuildMetadataSession(*metadataDir, *dryRun)
		if err != nil {
			return err
		}
	}
	if cfg.CI == nil || cfg.CI.Build == nil || len(cfg.CI.Build.Containers) == 0 {
		fmt.Println("wfctl build image: no containers defined")
		return nil
	}

	for i := range cfg.CI.Build.Containers {
		ctr := cfg.CI.Build.Containers[i]
		if !shouldInclude(ctr.Name, filter) {
			continue
		}
		tag := *tagOverride
		if tag == "" {
			tag = "latest"
		}

		if ctr.External {
			resolvedTag := resolveExternalTag(ctr, tag)
			imageRef := buildExternalImageRef(ctr, resolvedTag, cfg.CI.Registries)
			if *dryRun {
				fmt.Fprintf(out, "[dry-run] external image: %s → %s\n", ctr.Name, imageRef)
			} else {
				fmt.Fprintf(out, "image: %s resolved from external source %s\n", ctr.Name, imageRef)
			}
			continue
		}

		method := ctr.Method
		if method == "" {
			method = "dockerfile"
		}

		hardened := cfg.CI.Build.Security != nil && cfg.CI.Build.Security.Hardened
		switch method {
		case "ko":
			if err := buildWithKo(ctr, tag, *dryRun, out); err != nil {
				return fmt.Errorf("ko build %q: %w", ctr.Name, err)
			}
		default: // dockerfile
			metadataFile := ""
			if metadata != nil {
				metadataFile = metadata.nextPath()
			}
			if err := buildWithDockerfileRunner(ctr, tag, *dryRun, hardened, *pushImages, cfg.CI.Registries, out, metadataFile, run); err != nil {
				return fmt.Errorf("dockerfile build %q: %w", ctr.Name, err)
			}
			if metadata != nil && *dryRun {
				metadata.targets = append(metadata.targets, buildMetadataTarget{Name: ctr.Name})
			}
			if metadata != nil && !*dryRun {
				refs := []string{imageRefForContainer(ctr, tag, cfg.CI.Registries)}
				if *pushImages && len(ctr.PushTo) > 0 {
					refs = append(refs, allImageRefsForContainer(ctr, tag, cfg.CI.Registries)[1:]...)
				}
				if err := metadata.record(ctr.Name, refs); err != nil {
					return err
				}
			}
		}
	}
	if metadata != nil && !*dryRun {
		return metadata.complete()
	}
	return nil
}

func buildWithDockerfile(ctr config.CIContainerTarget, tag string, dryRun bool, hardened bool, push bool, registries []config.CIRegistry, out io.Writer) error {
	return buildWithDockerfileRunner(ctr, tag, dryRun, hardened, push, registries, out, "", (*exec.Cmd).Run)
}

func buildWithDockerfileRunner(ctr config.CIContainerTarget, tag string, dryRun, hardened, push bool, registries []config.CIRegistry, out io.Writer, metadataFile string, run func(*exec.Cmd) error) error {
	dockerfile := ctr.Dockerfile
	if dockerfile == "" {
		dockerfile = "Dockerfile"
	}

	imageRef := imageRefForContainer(ctr, tag, registries)
	// hardened mode uses buildx for provenance/SBOM attestation support.
	var args []string
	if hardened {
		args = []string{"buildx", "build", "--file", dockerfile, "--tag", imageRef}
	} else {
		args = []string{"build", "--file", dockerfile, "--tag", imageRef}
	}

	// Platforms (BuildKit multi-arch).
	if len(ctr.Platforms) > 0 {
		args = append(args, "--platform", strings.Join(ctr.Platforms, ","))
	}

	// Build args.
	for k, v := range ctr.BuildArgs {
		args = append(args, "--build-arg", k+"="+v)
	}

	// Secrets.
	for _, s := range ctr.Secrets {
		if s.Env != "" {
			args = append(args, "--secret", fmt.Sprintf("id=%s,env=%s", s.ID, s.Env))
		} else if s.Src != "" {
			args = append(args, "--secret", fmt.Sprintf("id=%s,src=%s", s.ID, s.Src))
		}
	}

	// Cache.
	if ctr.Cache != nil {
		if ctr.Cache.From != nil {
			for _, ref := range ctr.Cache.From {
				if ref.Ref != "" {
					args = append(args, "--cache-from", ref.Ref)
				}
			}
		}
		for _, ref := range ctr.Cache.To {
			if ref.Ref != "" {
				args = append(args, "--cache-to", ref.Ref)
			}
		}
	}

	// Build target (multi-stage).
	if ctr.Target != "" {
		args = append(args, "--target", ctr.Target)
	}

	// T33: BuildKit provenance attestation when hardened=true.
	if hardened {
		// Warn only in dry-run: in live mode DOCKER_BUILDKIT=1 is already forced on cmd.Env.
		if dryRun && os.Getenv("DOCKER_BUILDKIT") != "1" {
			fmt.Fprintf(out, "warning: DOCKER_BUILDKIT is not set to 1; provenance attestation requires BuildKit\n")
		}
		args = append(args, "--provenance=mode=max", "--sbom=true")
		// The docker-container driver caches the build result but does not export
		// it unless --push or --load is explicitly specified.
		if push && len(ctr.PushTo) > 0 {
			// Multi-registry: add every push_to ref as a --tag flag so buildx
			// pushes to all registries in a single invocation.
			allRefs := allImageRefsForContainer(ctr, tag, registries)
			for _, ref := range allRefs[1:] {
				args = append(args, "--tag", ref)
			}
			args = append(args, "--push")
		} else if len(ctr.Platforms) <= 1 {
			// Single-platform with no push (or no push_to): load into local daemon.
			// Multi-platform + no-push: --load is unsupported; leave in buildkit cache.
			args = append(args, "--load")
		}
	}

	if metadataFile != "" {
		args = append(args, "--metadata-file", metadataFile)
	}
	args = append(args, ".")

	if dryRun {
		fmt.Fprintf(out, "[dry-run] docker %s\n", strings.Join(args, " "))
		return nil
	}

	if hardened {
		// buildx with the docker-container driver is required for attestation flags.
		// Verify a non-default builder is active; the default "docker" driver rejects --provenance.
		if err := run(exec.Command("docker", "buildx", "inspect", "--bootstrap")); err != nil {
			return fmt.Errorf("hardened build requires docker buildx: run 'docker buildx create --use' "+
				"or add '%s' to your CI workflow (%w)", githubActionsDockerSetupBuildxRef, err)
		}
	}

	if metadataFile != "" {
		if _, err := os.Lstat(metadataFile); !os.IsNotExist(err) {
			return errBuildMetadata
		}
	}

	//nolint:gosec // G204: docker command constructed from validated config fields
	cmd := exec.Command("docker", args...)
	cmd.Stdout = out
	cmd.Stderr = out
	cmd.Env = append(os.Environ(), "DOCKER_BUILDKIT=1")
	return run(cmd)
}

func buildWithKo(ctr config.CIContainerTarget, tag string, dryRun bool, out io.Writer) error {
	pkg := ctr.KoPackage
	if pkg == "" {
		pkg = "."
	}

	args := []string{"build"}
	if len(ctr.Platforms) > 0 {
		args = append(args, "--platform", strings.Join(ctr.Platforms, ","))
	}
	if ctr.KoBare {
		args = append(args, "--bare")
	}
	if ctr.KoBaseImage != "" {
		args = append(args, "--base-import-paths")
	}
	args = append(args, pkg)

	if dryRun {
		fmt.Fprintf(out, "[dry-run] ko %s\n", strings.Join(args, " "))
		return nil
	}

	cmd := exec.Command("ko", args...)
	cmd.Stdout = out
	cmd.Stderr = out
	return cmd.Run()
}

// resolveExternalTag resolves the image tag for an external container via
// the TagFrom chain (env var → shell command) falling back to ctr.Tag or "latest".
func resolveExternalTag(ctr config.CIContainerTarget, fallback string) string {
	if ctr.Source != nil {
		for _, entry := range ctr.Source.TagFrom {
			if entry.Env != "" {
				if v := os.Getenv(entry.Env); v != "" {
					return v
				}
			}
			if entry.Command != "" {
				out, err := exec.Command("sh", "-c", entry.Command).Output() //nolint:gosec
				if err == nil && len(out) > 0 {
					return strings.TrimSpace(string(out))
				}
			}
		}
	}
	if fallback != "" && fallback != "latest" {
		return fallback
	}
	if ctr.Tag != "" {
		return ctr.Tag
	}
	return "latest"
}

// buildExternalImageRef constructs the full image reference for an external container.
// It resolves the registry path from the first push_to entry in registries.
func buildExternalImageRef(ctr config.CIContainerTarget, tag string, registries []config.CIRegistry) string {
	if ctr.Source != nil && ctr.Source.Ref != "" {
		return ctr.Source.Ref + ":" + tag
	}
	// Fallback: build from registry path + container name.
	for _, regName := range ctr.PushTo {
		for _, reg := range registries {
			if reg.Name == regName {
				return reg.Path + "/" + ctr.Name + ":" + tag
			}
		}
	}
	return ctr.Name + ":" + tag
}

func imageRefForContainer(ctr config.CIContainerTarget, tag string, registries []config.CIRegistry) string {
	for _, regName := range ctr.PushTo {
		for _, reg := range registries {
			if reg.Name == regName {
				return reg.Path + "/" + ctr.Name + ":" + tag
			}
		}
	}
	// Fall back to raw push_to name when no registry path is configured.
	if len(ctr.PushTo) > 0 {
		return ctr.PushTo[0] + "/" + ctr.Name + ":" + tag
	}
	return ctr.Name + ":" + tag
}

// allImageRefsForContainer returns image refs for every registry listed in push_to[].
// Falls back to local name:tag when push_to is empty.
// Used by hardened buildx builds to populate multiple --tag flags so all registries
// are pushed in a single buildx invocation.
func allImageRefsForContainer(ctr config.CIContainerTarget, tag string, registries []config.CIRegistry) []string {
	if len(ctr.PushTo) == 0 {
		return []string{ctr.Name + ":" + tag}
	}
	regMap := make(map[string]string, len(registries))
	for _, reg := range registries {
		regMap[reg.Name] = reg.Path
	}
	refs := make([]string, 0, len(ctr.PushTo))
	for _, regName := range ctr.PushTo {
		if path, ok := regMap[regName]; ok {
			refs = append(refs, path+"/"+ctr.Name+":"+tag)
		} else {
			// Fall back to raw registry name when path not configured.
			refs = append(refs, regName+"/"+ctr.Name+":"+tag)
		}
	}
	return refs
}
