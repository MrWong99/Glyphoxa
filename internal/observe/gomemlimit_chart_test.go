package observe_test

import (
	"bytes"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const (
	gomemlimitHelperEnv = "GLYPHOXA_TEST_GOMEMLIMIT_HELPER"
	chartDir            = "../../deploy/charts/glyphoxa"
)

// TestGoMemLimitHelperProcess is invoked in a subprocess by
// TestChartGoMemLimitAcceptedByGoRuntime to observe how the real Go runtime
// parses a given GOMEMLIMIT environment variable.
func TestGoMemLimitHelperProcess(t *testing.T) {
	if os.Getenv(gomemlimitHelperEnv) != "1" {
		return
	}
	fmt.Printf("LIMIT=%d\n", debug.SetMemoryLimit(-1))
	os.Exit(0)
}

func probeGoRuntimeMemLimit(t *testing.T, val string) (int64, string, error) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.Command(exe, "-test.run=^TestGoMemLimitHelperProcess$")
	env := make([]string, 0, len(os.Environ())+2)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GOMEMLIMIT=") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, gomemlimitHelperEnv+"=1", "GOMEMLIMIT="+val)
	cmd.Env = env

	out, err := cmd.CombinedOutput()
	outStr := string(out)
	if err != nil {
		return 0, outStr, err
	}
	for _, line := range strings.Split(outStr, "\n") {
		if after, ok := strings.CutPrefix(line, "LIMIT="); ok {
			n, parseErr := strconv.ParseInt(strings.TrimSpace(after), 10, 64)
			if parseErr != nil {
				t.Fatalf("parse helper output %q: %v", outStr, parseErr)
			}
			return n, outStr, nil
		}
	}
	t.Fatalf("helper did not print LIMIT= line; output: %q", outStr)
	return 0, outStr, nil
}

// TestChartGoMemLimitAcceptedByGoRuntime pins #608 end-to-end against the real
// Go runtime:
//  1. Every Go-formatted GOMEMLIMIT value emitted by the Helm helper (and the
//     actual rendered web/voice manifests when `helm` is installed) is accepted
//     by the Go runtime with the expected byte limit.
//  2. Raw Kubernetes suffixes such as "512Mi" are rejected by the Go runtime,
//     proving why the chart converts limits.memory into Go's MiB/KiB/B syntax.
func TestChartGoMemLimitAcceptedByGoRuntime(t *testing.T) {
	t.Parallel()

	const (
		KiB = 1024
		MiB = 1024 * KiB
		GiB = 1024 * MiB
	)

	validCases := []struct {
		name      string
		val       string
		wantBytes int64
	}{
		{name: "web default 512Mi at 0.9", val: "460MiB", wantBytes: 460 * MiB},
		{name: "voice default 1Gi at 0.9", val: "921MiB", wantBytes: 921 * MiB},
		{name: "2Gi at 0.9", val: "1843MiB", wantBytes: 1843 * MiB},
		{name: "1.5Gi at 0.9", val: "1382MiB", wantBytes: 1382 * MiB},
		{name: "decimal 1000M at 0.9", val: "858MiB", wantBytes: 858 * MiB},
		{name: "small KiB limit", val: "460KiB", wantBytes: 460 * KiB},
		{name: "tiny byte limit", val: "921B", wantBytes: 921},
		{name: "explicit GiB override", val: "1GiB", wantBytes: 1 * GiB},
		{name: "explicit off", val: "off", wantBytes: math.MaxInt64},
	}

	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, out, err := probeGoRuntimeMemLimit(t, tc.val)
			if err != nil {
				t.Fatalf("Go runtime rejected GOMEMLIMIT=%q: %v\noutput: %s", tc.val, err, out)
			}
			if got != tc.wantBytes {
				t.Errorf("GOMEMLIMIT=%q -> SetMemoryLimit(-1) = %d, want %d", tc.val, got, tc.wantBytes)
			}
		})
	}

	t.Run("kubernetes Mi suffix is rejected by Go runtime", func(t *testing.T) {
		t.Parallel()
		_, out, err := probeGoRuntimeMemLimit(t, "512Mi")
		if err == nil {
			t.Fatalf("expected Go runtime to reject GOMEMLIMIT=512Mi, but subprocess exited 0: %s", out)
		}
		if !strings.Contains(out, "malformed GOMEMLIMIT") {
			t.Errorf("expected malformed GOMEMLIMIT diagnostic, got: %s", out)
		}
	})

	if helmPath, err := exec.LookPath("helm"); err == nil {
		t.Run("rendered chart web and voice GOMEMLIMIT values pass Go runtime", func(t *testing.T) {
			ciValues := filepath.Join(chartDir, "ci", "ci-values.yaml")
			cmd := exec.Command(helmPath, "template", "gomemlimit-test", chartDir,
				"--values", ciValues,
				"--show-only", "templates/web-deployment.yaml",
				"--show-only", "templates/voice-deployment.yaml",
			)
			rendered, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("helm template failed: %v\n%s", err, rendered)
			}

			gotByContainer := extractGoMemLimits(t, rendered)
			for _, want := range []struct {
				container string
				val       string
				bytes     int64
			}{
				{container: "web", val: "460MiB", bytes: 460 * MiB},
				{container: "voice", val: "921MiB", bytes: 921 * MiB},
			} {
				gotVal, ok := gotByContainer[want.container]
				if !ok {
					t.Fatalf("rendered %s Deployment is missing GOMEMLIMIT env var", want.container)
				}
				if gotVal != want.val {
					t.Errorf("%s rendered GOMEMLIMIT = %q, want %q", want.container, gotVal, want.val)
				}
				gotBytes, out, probeErr := probeGoRuntimeMemLimit(t, gotVal)
				if probeErr != nil {
					t.Fatalf("Go runtime rejected rendered %s GOMEMLIMIT=%q: %v\n%s", want.container, gotVal, probeErr, out)
				}
				if gotBytes != want.bytes {
					t.Errorf("%s GOMEMLIMIT=%q -> %d bytes, want %d", want.container, gotVal, gotBytes, want.bytes)
				}
			}
		})
	}
}

func extractGoMemLimits(t *testing.T, manifest []byte) map[string]string {
	t.Helper()
	type envVar struct {
		Name  string `yaml:"name"`
		Value string `yaml:"value"`
	}
	type container struct {
		Name string   `yaml:"name"`
		Env  []envVar `yaml:"env"`
	}
	type deployment struct {
		Kind string `yaml:"kind"`
		Spec struct {
			Template struct {
				Spec struct {
					Containers []container `yaml:"containers"`
				} `yaml:"spec"`
			} `yaml:"template"`
		} `yaml:"spec"`
	}

	out := make(map[string]string)
	dec := yaml.NewDecoder(bytes.NewReader(manifest))
	for {
		var doc deployment
		err := dec.Decode(&doc)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("decode rendered manifest: %v", err)
		}
		if doc.Kind != "Deployment" {
			continue
		}
		for _, c := range doc.Spec.Template.Spec.Containers {
			for _, e := range c.Env {
				if e.Name == "GOMEMLIMIT" {
					out[c.Name] = e.Value
				}
			}
		}
	}
	return out
}
