// Package ci holds repository-level invariant tests for the GitHub Actions
// workflows — cross-file contracts that no single workflow's own run can
// enforce, because the violating workflow only executes long after the PR that
// broke it is merged (e.g. release-image.yml runs on the first v* tag).
package ci

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// workflow mirrors just enough of the GitHub Actions schema to inspect steps
// and timeouts.
type workflow struct {
	Jobs map[string]struct {
		Uses           string `yaml:"uses"`
		TimeoutMinutes int    `yaml:"timeout-minutes"`
		Steps          []step `yaml:"steps"`
	} `yaml:"jobs"`
}

type step struct {
	Name           string         `yaml:"name"`
	Uses           string         `yaml:"uses"`
	Run            string         `yaml:"run"`
	With           map[string]any `yaml:"with"`
	TimeoutMinutes int            `yaml:"timeout-minutes"`
}

// TestDockerBuildJobsProvisionGeneratedStubs enforces the build-context
// contract stated in Dockerfile ("The generated protobuf/Connect stubs (gen/,
// gitignored, ADR-0039) are expected to ALREADY exist in the build context"):
// every workflow job that runs a docker build of this repo must, in an earlier
// step of the same job, either run `buf generate` or download the `gen`
// artifact produced by ci.yml's proto job.
//
// The invariant is cross-file and latent — CI stays green when it breaks,
// because the broken job (release-image.yml's publish) only runs on a release
// tag. That is exactly how #75 shipped the regression reported in #139.
func TestDockerBuildJobsProvisionGeneratedStubs(t *testing.T) {
	eachDockerBuildJob(t, func(t *testing.T, file, jobName string, steps []step, build int) {
		if !provisionsGen(steps[:build]) {
			t.Errorf(
				"%s: job %q runs docker/build-push-action (step %d) without an earlier step providing gen/ "+
					"(`buf generate` or download-artifact `gen`); the Dockerfile's `COPY . .` + `go build` "+
					"cannot compile without the gitignored stubs in the context",
				file, jobName, build,
			)
		}
	})
}

// TestDockerBuildJobsEmbedRealSPA enforces the build-context contract the #114
// ADR-0034 amendment adds ("The SPA bundle is context-fed, not built in the
// image"): every workflow job that runs a docker build of this repo must, in an
// earlier step of the same job, provision the REAL built SPA bundle into
// internal/spa/dist — either by downloading the `spa-dist` artifact (ci.yml's
// `web` job builds and uploads it) or by building it in-job (release-image.yml's
// publish can't cross-workflow the artifact, so it runs `npm run build` itself,
// exactly as it self-generates gen/).
//
// Like the gen invariant, this is cross-file and latent: without it a docker
// build silently embeds the committed placeholder index.html instead of the
// console, and the release path only runs on a v* tag — long after the PR that
// broke it merged.
func TestDockerBuildJobsEmbedRealSPA(t *testing.T) {
	eachDockerBuildJob(t, func(t *testing.T, file, jobName string, steps []step, build int) {
		if !provisionsRealSPA(steps[:build]) {
			t.Errorf(
				"%s: job %q runs docker/build-push-action (step %d) without an earlier step providing the real "+
					"SPA bundle (download-artifact `spa-dist` or `npm run build`); the Dockerfile's `COPY . .` "+
					"would then embed the committed placeholder internal/spa/dist/index.html, not the console",
				file, jobName, build,
			)
		}
	})
}

// maxJobTimeoutMinutes is the ceiling for a job's timeout-minutes. The slowest
// job (integration) runs its go test with -timeout 20m; an hour leaves room
// for setup without letting a hang run for most of GitHub's 360-minute default.
const maxJobTimeoutMinutes = 60

// TestEveryJobDeclaresATimeout enforces that every job in every workflow bounds
// itself with timeout-minutes. Without one a job falls back to GitHub's
// 360-minute default, and a hung step does more than waste runner time: on
// 2026-11-20 the e2e job's "Delete k3d cluster" step hung for 90 minutes after
// a failed smoke test and hid the failure (#693).
func TestEveryJobDeclaresATimeout(t *testing.T) {
	eachWorkflow(t, func(file string, wf workflow) {
		for jobName, job := range wf.Jobs {
			if job.TimeoutMinutes <= 0 || job.TimeoutMinutes > maxJobTimeoutMinutes {
				t.Errorf(
					"%s: job %q has timeout-minutes %d, want 1..%d; an unbounded job runs up to GitHub's "+
						"360-minute default, and a hung job hides the real failure behind it (#693)",
					file, jobName, job.TimeoutMinutes, maxJobTimeoutMinutes,
				)
			}
		}
	})
}

// TestK3dTeardownStepsAreBounded enforces that every step deleting a k3d
// cluster carries its own short step-level timeout-minutes. Teardown runs under
// `if: always()` after the smoke test, so it is the step that hung in #693; the
// job-level bound alone would still leave the failed smoke result waiting
// behind it for the rest of the job's budget.
func TestK3dTeardownStepsAreBounded(t *testing.T) {
	found := false
	eachWorkflow(t, func(file string, wf workflow) {
		for jobName, job := range wf.Jobs {
			for _, s := range job.Steps {
				if !strings.Contains(s.Run, "k3d cluster delete") {
					continue
				}
				found = true
				if s.TimeoutMinutes < 1 || s.TimeoutMinutes > 10 {
					t.Errorf(
						"%s: job %q step %q deletes a k3d cluster with step timeout-minutes %d, want 1..10; "+
							"a wedged teardown must be cut quickly so the job reports the failed smoke test (#693)",
						file, jobName, s.Name, s.TimeoutMinutes,
					)
				}
			}
		}
	})
	if !found {
		t.Error("no `k3d cluster delete` step found in any workflow — did the e2e teardown move or get renamed?")
	}
}

var (
	// fullCommitSHAPattern matches a pinned external GitHub Action reference
	// (`owner/repo@<40-hex>` or `owner/repo/subpath@<40-hex>`).
	fullCommitSHAPattern = regexp.MustCompile(`^[^/\s]+/[^@\s]+@[0-9a-f]{40}$`)
	// pinnedActionLinePattern verifies a raw `uses:` line for an external action
	// carries a trailing `# v...` version comment so Dependabot can keep
	// updating the SHA pin cleanly (#826).
	pinnedActionLinePattern = regexp.MustCompile(`uses:\s+[^/\s]+/[^@\s]+@[0-9a-f]{40}\s+#\s+\S+`)
)

// TestEveryActionPinnedToCommitSHA enforces that every third-party GitHub Action
// (and external reusable workflow) across .github/workflows/*.yml is pinned to
// a full 40-char commit SHA with a trailing version comment (#826). Mutable
// major tags like @v7 can be silently retargeted upstream.
func TestEveryActionPinnedToCommitSHA(t *testing.T) {
	files := workflowFiles(t)
	checked := 0
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var wf workflow
		if err := yaml.Unmarshal(raw, &wf); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		base := filepath.Base(file)

		checkUses := func(where, uses string) {
			uses = strings.TrimSpace(uses)
			if uses == "" || strings.HasPrefix(uses, "./") || strings.HasPrefix(uses, "docker://") {
				return
			}
			checked++
			if !fullCommitSHAPattern.MatchString(uses) {
				t.Errorf("%s: %s uses unpinned action %q — pin to a full 40-char commit SHA with a trailing `# vX.Y.Z` comment (#826)",
					base, where, uses)
			}
		}

		for jobName, job := range wf.Jobs {
			checkUses("job "+jobName, job.Uses)
			for i, s := range job.Steps {
				checkUses(fmt.Sprintf("job %q step %d (%s)", jobName, i, s.Name), s.Uses)
			}
		}

		// Also check raw lines so every external `uses:` carries a trailing
		// version comment for Dependabot (#826).
		for lineNum, line := range strings.Split(string(raw), "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "#") {
				continue
			}
			idx := strings.Index(trimmed, "uses:")
			if idx < 0 {
				continue
			}
			// Only match YAML key `uses:` (either `- uses:` or `uses:`).
			prefix := strings.TrimSpace(trimmed[:idx])
			if prefix != "" && prefix != "-" {
				continue
			}
			rest := strings.TrimSpace(trimmed[idx+len("uses:"):])
			if rest == "" || strings.HasPrefix(rest, "./") || strings.HasPrefix(rest, "docker://") {
				continue
			}
			if !pinnedActionLinePattern.MatchString(trimmed) {
				t.Errorf("%s:%d: %q must pin to a 40-char commit SHA with a trailing version comment (`@<sha> # vX.Y.Z`, #826)",
					base, lineNum+1, trimmed)
			}
		}
	}
	if checked == 0 {
		t.Fatal("checked 0 GitHub Action references — workflow discovery broken?")
	}
}

// TestReleaseImageEmitsSBOMAndProvenance pins #826's attestation requirement:
// every pushing docker/build-push-action step in release-image.yml must set
// `sbom: true` and `provenance: mode=max`.
func TestReleaseImageEmitsSBOMAndProvenance(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot, ".github", "workflows", "release-image.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var wf workflow
	if err := yaml.Unmarshal(raw, &wf); err != nil {
		t.Fatal(err)
	}
	pushes := 0
	for jobName, job := range wf.Jobs {
		for i, s := range job.Steps {
			if !strings.HasPrefix(s.Uses, "docker/build-push-action") || s.With["push"] != true {
				continue
			}
			pushes++
			if s.With["sbom"] != true {
				t.Errorf("release-image.yml job %q step %d (%s): pushing docker/build-push-action must set `sbom: true` (#826)",
					jobName, i, s.Name)
			}
			if prov, _ := s.With["provenance"].(string); prov != "mode=max" {
				t.Errorf("release-image.yml job %q step %d (%s): pushing docker/build-push-action has provenance=%q, want `mode=max` (#826)",
					jobName, i, s.Name, prov)
			}
		}
	}
	if pushes == 0 {
		t.Fatal("release-image.yml has no pushing docker/build-push-action step")
	}
}

// TestChartImageTagsArePinned guards deploy/charts/glyphoxa/values.yaml against
// `:latest` (or other floating) container image tags regressing (#826).
func TestChartImageTagsArePinned(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot, "deploy", "charts", "glyphoxa", "values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var values map[string]any
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatalf("parse values.yaml: %v", err)
	}

	floating := map[string]bool{
		"latest":  true,
		"main":    true,
		"master":  true,
		"edge":    true,
		"nightly": true,
		"pg17":    true,
	}

	foundTags := map[string]string{}
	var walk func(path string, node any)
	walk = func(path string, node any) {
		switch typed := node.(type) {
		case []any:
			for i, item := range typed {
				walk(fmt.Sprintf("%s[%d]", path, i), item)
			}
			return
		case map[string]any:
			if repo, hasRepo := typed["repository"]; hasRepo {
				if tagVal, hasTag := typed["tag"]; hasTag {
					repoStr := strings.TrimSpace(fmt.Sprint(repo))
					tagStr := strings.TrimSpace(fmt.Sprint(tagVal))
					if tagVal == nil {
						tagStr = ""
					}
					foundTags[path] = tagStr
					if floating[strings.ToLower(tagStr)] {
						t.Errorf("values.yaml %s (%s): tag %q is a mutable floating tag — pin to an explicit immutable release tag (#826)",
							path, repoStr, tagStr)
					}
				}
			}
			for k, v := range typed {
				next := k
				if path != "" {
					next = path + "." + k
				}
				walk(next, v)
			}
		}
	}
	walk("", values)

	for _, required := range []string{
		"ollama.image",
		"backup.offsite.image",
		"cloudflared.image",
		"postgres.image",
		"monitoring.image",
	} {
		tag, ok := foundTags[required]
		if !ok {
			t.Errorf("values.yaml missing expected image block %q", required)
			continue
		}
		if tag == "" {
			t.Errorf("values.yaml %s.tag must be pinned to an explicit non-empty release tag (#826)", required)
		}
	}
}

// eachDockerBuildJob parses every workflow file and invokes fn for each job that
// runs a docker/build-push-action step, passing that step's index so callers can
// assert on the steps that precede it.
func eachDockerBuildJob(t *testing.T, fn func(t *testing.T, file, jobName string, steps []step, build int)) {
	t.Helper()
	eachWorkflow(t, func(file string, wf workflow) {
		for jobName, job := range wf.Jobs {
			build := dockerBuildIndex(job.Steps)
			if build < 0 {
				continue
			}
			fn(t, file, jobName, job.Steps, build)
		}
	})
}

func workflowFiles(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join("..", "..", ".github", "workflows", "*.yml"))
	if err != nil {
		t.Fatal(err)
	}
	yamls, err := filepath.Glob(filepath.Join("..", "..", ".github", "workflows", "*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	files = append(files, yamls...)
	if len(files) == 0 {
		t.Fatal("no workflow files found — glob path wrong?")
	}
	return files
}

// eachWorkflow parses every workflow file and invokes fn with its base name and
// parsed contents.
func eachWorkflow(t *testing.T, fn func(file string, wf workflow)) {
	t.Helper()
	for _, file := range workflowFiles(t) {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var wf workflow
		if err := yaml.Unmarshal(raw, &wf); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		fn(filepath.Base(file), wf)
	}
}

// dockerBuildIndex returns the index of the first docker build step, -1 if none.
func dockerBuildIndex(steps []step) int {
	for i, s := range steps {
		if strings.HasPrefix(s.Uses, "docker/build-push-action") {
			return i
		}
	}
	return -1
}

// provisionsGen reports whether any of the given steps puts the generated
// stubs into the working tree: running buf generate, or restoring the `gen`
// artifact uploaded by ci.yml's proto job.
func provisionsGen(steps []step) bool {
	for _, s := range steps {
		if strings.Contains(s.Run, "buf generate") {
			return true
		}
		if strings.HasPrefix(s.Uses, "actions/download-artifact") {
			if name, ok := s.With["name"].(string); ok && name == "gen" {
				return true
			}
		}
	}
	return false
}

// provisionsRealSPA reports whether any of the given steps puts the real built
// SPA bundle into the working tree (internal/spa/dist): building it in-job with
// `npm run build`, or restoring the `spa-dist` artifact uploaded by ci.yml's
// `web` job.
func provisionsRealSPA(steps []step) bool {
	for _, s := range steps {
		if strings.Contains(s.Run, "npm run build") {
			return true
		}
		if strings.HasPrefix(s.Uses, "actions/download-artifact") {
			if name, ok := s.With["name"].(string); ok && name == "spa-dist" {
				return true
			}
		}
	}
	return false
}
