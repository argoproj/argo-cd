package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCheck(t *testing.T) {
	root := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = root
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	git("init")
	for _, name := range []string{"apps/dev.yaml", "apps/team/prod.yaml", "apps/team/test.yaml"} {
		path := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte("env: example"), 0o600))
	}
	git("add", ".")
	for _, tc := range []struct {
		name, rules, want string
	}{
		{"narrower include", `[{"path":"apps/*.yaml"}]`, "removed \"apps/team/prod.yaml\"\nremoved \"apps/team/test.yaml\"\n"},
		{"narrower exclusion", `[{"path":"apps/*.yaml","exclude":true},{"path":"apps/team/prod.yaml"}]`, "added \"apps/team/prod.yaml\"\n"},
		{"overlapping includes", `[{"path":"apps/*.yaml"},{"path":"apps/team/*.yaml"}]`, ""},
		{"excluded in both", `[{"path":"apps/team/*.yaml","exclude":true},{"path":"apps/*.yaml"}]`, ""},
		{"no matches", `[{"path":"other/*.yaml"}]`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			changed, err := check(t.Context(), root, strings.NewReader(tc.rules), &out)
			require.NoError(t, err)
			require.Equal(t, tc.want, out.String())
			require.Equal(t, tc.want != "", changed)
		})
	}
	for _, invalid := range []string{`[]`, `{}{}`, `[{"path":"{{.env}}/*.yaml"}]`, `[{"path":"../*"}]`, `[{"path":"apps/*"}]`, `[{"path":"a","exlude":true}]`} {
		var out bytes.Buffer
		_, err := check(t.Context(), root, strings.NewReader(invalid), &out)
		require.Error(t, err, invalid)
		require.Empty(t, out.String())
	}
}
