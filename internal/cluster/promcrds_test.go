package cluster

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// helm downloads the chart from the internet on every new cluster, and one
// lost connection is no reason to fail the cluster's creation. A download that
// keeps failing is reported.
func TestInstallPrometheusOperatorCRDsRetries(t *testing.T) {
	for _, tt := range []struct {
		name     string
		failures int
		installs int
		wantErr  bool
	}{
		{name: "first try", installs: 1},
		{name: "two failures", failures: 2, installs: 3},
		{name: "always failing", failures: 9, installs: 3, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pause := chartRetryPause
			t.Cleanup(func() { chartRetryPause = pause })
			chartRetryPause = 0
			dir := t.TempDir()
			script := fmt.Sprintf(`#!/bin/sh
cd %q
case "$*" in
*upgrade*)
	echo >> installs
	n=0; while read -r _; do n=$((n+1)); done < installs
	[ $n -gt %d ] ;;
*) echo '[]' ;;
esac
`, dir, tt.failures)
			if err := os.WriteFile(filepath.Join(dir, "helm"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir)

			var out bytes.Buffer
			err := InstallPrometheusOperatorCRDs(&out, "c1", DefaultPromCRDsRelease, "29.0.0", nil)
			if (err != nil) != tt.wantErr {
				t.Errorf("InstallPrometheusOperatorCRDs = %v, want an error: %v\n%s", err, tt.wantErr, out.String())
			}
			installs, err := os.ReadFile(filepath.Join(dir, "installs"))
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Count(string(installs), "\n"); got != tt.installs {
				t.Errorf("helm was asked to install %d times, want %d", got, tt.installs)
			}
		})
	}
}
