package main

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestChartUserRequestMetricsOptIn(t *testing.T) {
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("Helm is required for chart regression tests")
	}

	for _, tc := range []struct {
		name    string
		values  []string
		wantTTL string
		wantMax string
	}{
		{name: "defaults"},
		{name: "pinned older server image", values: []string{"--set-string", "server.image.tag=0.6.0"}},
		{name: "string opt-out with pinned older server image", values: []string{"--set-string", "monitoring.userRequestMetricsEnabled=false,server.image.tag=0.6.0"}},
		{name: "scraping enabled", values: []string{"--set", "monitoring.enabled=true"}},
		{name: "per-user opt-in", values: []string{"--set", "monitoring.userRequestMetricsEnabled=true"}, wantTTL: "24h"},
		{name: "string per-user opt-in", values: []string{"--set-string", "monitoring.userRequestMetricsEnabled=true"}, wantTTL: "24h"},
		{name: "custom TTL", values: []string{"--set", "monitoring.userRequestMetricsEnabled=true,monitoring.userRequestSeriesTTL=2h"}, wantTTL: "2h"},
		{name: "user cap", values: []string{"--set", "monitoring.userRequestMetricsEnabled=true,monitoring.userRequestMaxUsers=25"}, wantTTL: "24h", wantMax: "25"},
		{name: "string zero cap", values: []string{"--set-string", "monitoring.userRequestMetricsEnabled=true,monitoring.userRequestMaxUsers=0"}, wantTTL: "24h"},
		{name: "zero cap with leading zero", values: []string{"--set-string", "monitoring.userRequestMetricsEnabled=true,monitoring.userRequestMaxUsers=00"}, wantTTL: "24h"},
		{name: "zero cap with base prefix", values: []string{"--set-string", "monitoring.userRequestMetricsEnabled=true,monitoring.userRequestMaxUsers=0x0"}, wantTTL: "24h"},
		{name: "cap configured with per-user metrics off", values: []string{"--set", "monitoring.userRequestMaxUsers=25"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{"template", "test", "../chart", "--show-only", "templates/deployment.yaml"}
			out, err := exec.Command(helm, append(args, tc.values...)...).CombinedOutput()
			require.NoError(t, err, "%s", out)
			deployment := string(out)
			if tc.wantTTL == "" {
				require.NotContains(t, deployment, "-user-request-metrics-enabled")
				require.NotContains(t, deployment, "-user-request-series-ttl")
			} else {
				require.Contains(t, deployment, `"-user-request-metrics-enabled=true"`)
				require.Contains(t, deployment, `"-user-request-series-ttl=`+tc.wantTTL+`"`)
			}
			if tc.wantMax == "" {
				require.NotContains(t, deployment, "-user-request-max-users")
			} else {
				require.Contains(t, deployment, `"-user-request-max-users=`+tc.wantMax+`"`)
			}
		})
	}
}

func TestChartRoutingArguments(t *testing.T) {
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("Helm is required for chart regression tests")
	}

	for _, tc := range []struct {
		name   string
		values []string
		want   []string
	}{
		{"defaults", nil, []string{"", "", ""}},
		{"older server image with all modes enabled", []string{"--set-string", "server.image.tag=0.6.0,routing.hostname=true,routing.headers=true,routing.path=true"}, []string{"", "", ""}},
		{"hostname only", []string{"--set", "routing.headers=false,routing.path=false"}, []string{"", "false", "false"}},
		{"headers only", []string{"--set", "routing.hostname=false,routing.path=false"}, []string{"false", "", "false"}},
		{"path only", []string{"--set", "routing.hostname=false,routing.headers=false"}, []string{"false", "false", ""}},
		{"all modes disabled", []string{"--set", "routing.hostname=false,routing.headers=false,routing.path=false"}, []string{"false", "false", "false"}},
		{"missing routing values", []string{"--set", "routing=null"}, []string{"", "", ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{"template", "test", "../chart", "--show-only", "templates/deployment.yaml"}
			out, err := exec.Command(helm, append(args, tc.values...)...).CombinedOutput()
			require.NoError(t, err, "%s", out)
			deployment := string(out)
			for i, mode := range []string{"hostname", "headers", "path"} {
				flag := "-routing-" + mode
				if tc.want[i] == "" {
					require.NotContains(t, deployment, flag)
				} else {
					require.Contains(t, deployment, `"`+flag+"="+tc.want[i]+`"`)
				}
			}
		})
	}
}

func TestChartTimeoutArguments(t *testing.T) {
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("Helm is required for chart regression tests")
	}
	for _, tc := range []struct {
		name      string
		overrides map[string]any
		remove    []string
		wantAuth  string
		wantYT    string
	}{
		{"defaults", nil, nil, "-auth-check-timeout=800ms", "-yt-light-request-timeout=10s"},
		{"custom", map[string]any{"authCheckTimeout": "2.5s", "ytLightRequestTimeout": "25s"}, nil, "-auth-check-timeout=2.5s", "-yt-light-request-timeout=25s"},
		{"reuse previous release values", nil, []string{"authCheckTimeout", "ytLightRequestTimeout"}, "", ""},
		{"missing auth setting", nil, []string{"authCheckTimeout"}, "", "-yt-light-request-timeout=10s"},
		{"missing YT setting", nil, []string{"ytLightRequestTimeout"}, "-auth-check-timeout=800ms", ""},
		{"explicit empty", map[string]any{"authCheckTimeout": "", "ytLightRequestTimeout": ""}, nil, "-auth-check-timeout=", "-yt-light-request-timeout="},
		{"explicit zero", map[string]any{"authCheckTimeout": 0, "ytLightRequestTimeout": 0}, nil, "-auth-check-timeout=0", "-yt-light-request-timeout=0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chart := filepath.Join(t.TempDir(), "chart")
			require.NoError(t, os.CopyFS(chart, os.DirFS("../chart")))
			valuesPath := filepath.Join(chart, "values.yaml")
			valuesBytes, err := os.ReadFile(valuesPath)
			require.NoError(t, err)
			var values map[string]any
			require.NoError(t, yaml.Unmarshal(valuesBytes, &values))
			timeouts := values["timeouts"].(map[string]any)
			for key, value := range tc.overrides {
				timeouts[key] = value
			}
			// --reuse-values renders the new templates with the previous chart's
			// defaults, which lack these newly introduced keys.
			for _, key := range tc.remove {
				delete(timeouts, key)
			}
			valuesBytes, err = yaml.Marshal(values)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(valuesPath, valuesBytes, 0600))
			out, err := exec.Command(helm, "template", "test", chart).CombinedOutput()
			require.NoError(t, err, "%s", out)
			decoder := yaml.NewDecoder(strings.NewReader(string(out)))
			var args []string
			for {
				var resource struct {
					Kind string `yaml:"kind"`
					Spec struct {
						Template struct {
							Spec struct {
								Containers []struct {
									Name string   `yaml:"name"`
									Args []string `yaml:"args"`
								} `yaml:"containers"`
							} `yaml:"spec"`
						} `yaml:"template"`
					} `yaml:"spec"`
				}
				if err := decoder.Decode(&resource); err == io.EOF {
					break
				} else {
					require.NoError(t, err)
				}
				if resource.Kind == "Deployment" {
					for _, container := range resource.Spec.Template.Spec.Containers {
						if container.Name == "server" {
							args = container.Args
						}
					}
				}
			}
			require.NotEmpty(t, args, "server container must be present")
			for prefix, want := range map[string]string{"-auth-check-timeout=": tc.wantAuth, "-yt-light-request-timeout=": tc.wantYT} {
				var got string
				for _, arg := range args {
					if strings.HasPrefix(arg, prefix) {
						got = arg
					}
				}
				require.Equal(t, want, got)
			}
		})
	}
}
