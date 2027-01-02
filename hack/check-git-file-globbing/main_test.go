package main

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func checkout(t *testing.T) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "checkout[1]")
	require.NoError(t, os.Mkdir(root, 0o700))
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
	return root
}

func TestCheck(t *testing.T) {
	root := checkout(t)
	for _, tc := range []struct {
		name, rules, want string
	}{
		{"narrower include", `[{"path":"apps/*.yaml"}]`, "removed \"apps/team/prod.yaml\"\nremoved \"apps/team/test.yaml\"\n"},
		{"narrower exclusion", `[{"path":"apps/*.yaml","exclude":true},{"path":"apps/team/prod.yaml"}]`, "added \"apps/team/prod.yaml\"\n"},
		{"overlapping includes", `[{"path":"apps/*.yaml"},{"path":"apps/team/*.yaml"}]`, ""},
		{"excluded in both", `[{"path":"apps/team/*.yaml","exclude":true},{"path":"apps/*.yaml"}]`, ""},
		{"recursive glob skips directories", `[{"path":"apps/**"}]`, ""},
		{"single star skips directories", `[{"path":"apps/*"}]`, "removed \"apps/team/prod.yaml\"\nremoved \"apps/team/test.yaml\"\n"},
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
	for _, invalid := range []string{`[]`, `{}{}`, `[{"path":"{{.env}}/*.yaml"}]`, `[{"path":"../*"}]`, `[{"path":"/apps/*.yaml"}]`, `[{"path":"a","exlude":true}]`} {
		var out bytes.Buffer
		_, err := check(t.Context(), root, strings.NewReader(invalid), &out)
		require.Error(t, err, invalid)
		require.Empty(t, out.String())
	}
}

func TestRun(t *testing.T) {
	root := checkout(t)
	const changed = `[{"path":"apps/*.yaml"}]`
	for _, tc := range []struct {
		name       string
		args       []string
		input      string
		code       int
		diagnostic string
	}{
		{"missing checkout", nil, "", 2, "usage:"},
		{"extra argument", []string{root, root}, "", 2, "usage:"},
		{"outside checkout", []string{t.TempDir()}, changed, 2, "expected the root"},
		{"unchanged", []string{root}, `[{"path":"apps/dev.yaml"}]`, 0, ""},
		{"changed", []string{root}, changed, 1, ""},
		{"invalid glob", []string{root}, `[{"path":"apps/["}]`, 2, "doublestar matching"},
		{"trailing input", []string{root}, changed + changed, 2, "one non-empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			require.Equal(t, tc.code, run(t.Context(), tc.args, strings.NewReader(tc.input), &stdout, &stderr))
			if tc.diagnostic != "" {
				require.Contains(t, stderr.String(), tc.diagnostic)
			} else {
				require.Empty(t, stderr.String())
			}
			if tc.code == 1 {
				require.Equal(t, "removed \"apps/team/prod.yaml\"\nremoved \"apps/team/test.yaml\"\n", stdout.String())
			} else {
				require.Empty(t, stdout.String())
			}
		})
	}
}

func TestCheckErrors(t *testing.T) {
	root := checkout(t)
	const rules = `[{"path":"apps/*.yaml"}]`
	r, w := io.Pipe()
	require.NoError(t, r.Close())
	_, err := check(t.Context(), root, strings.NewReader(rules), w)
	require.ErrorIs(t, err, io.ErrClosedPipe)
	require.NoError(t, w.Close())

	// Git still lists an indexed file removed from the worktree.
	require.NoError(t, os.Remove(filepath.Join(root, "apps", "dev.yaml")))
	_, err = check(t.Context(), root, strings.NewReader(rules), io.Discard)
	require.ErrorIs(t, err, os.ErrNotExist)

	require.NoError(t, os.Mkdir(filepath.Join(root, "apps", "dev.yaml"), 0o700))
	_, err = check(t.Context(), root, strings.NewReader(rules), io.Discard)
	require.ErrorContains(t, err, "non-regular file")
}
