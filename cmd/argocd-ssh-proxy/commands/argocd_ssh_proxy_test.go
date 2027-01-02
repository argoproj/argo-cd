package commands

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argoproj/argo-cd/v3/cmd/util"
	"github.com/argoproj/argo-cd/v3/util/errors"
	"github.com/argoproj/argo-cd/v3/util/git"
)

// Every error must reach main as a non-plain ExitError, which main logs to stderr: anything else
// is written to stdout, where it would corrupt the SSH connection.
func TestNewCommand_ErrorsAreExitErrors(t *testing.T) {
	tests := []struct {
		name        string
		args        []string
		proxyURL    string
		errContains string
	}{
		{name: "unknown flag", args: []string{"--bogus", "22"}, proxyURL: "socks5://proxy:1080", errContains: "unknown flag: --bogus"},
		{name: "unknown shorthand flag", args: []string{"-oProxyCommand=x", "22"}, proxyURL: "socks5://proxy:1080", errContains: "unknown shorthand flag"},
		{name: "wrong number of arguments", args: []string{"git.example.com"}, proxyURL: "socks5://proxy:1080", errContains: "expected 2 arguments (host and port), got 1"},
		{name: "proxy URL not set", args: []string{"git.example.com", "22"}, proxyURL: "", errContains: git.SSHProxyURLEnv + " is not set"},
		{name: "proxy URL rejected", args: []string{"git.example.com", "22"}, proxyURL: "http://proxy:3128", errContains: "unsafe proxy URL rejected"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(git.SSHProxyURLEnv, tt.proxyURL)
			var out bytes.Buffer
			command := NewCommand()
			command.SilenceErrors = true
			command.SilenceUsage = true
			command.SetOut(&out)
			command.SetArgs(tt.args)

			err := command.Execute()

			var exitErr *util.ExitError
			require.ErrorAs(t, err, &exitErr)
			assert.False(t, exitErr.IsPlainText())
			assert.Equal(t, errors.ErrorGeneric, exitErr.ExitCode())
			assert.Contains(t, exitErr.Message(), tt.errContains)
			assert.Empty(t, out.String())
		})
	}
}
