package commands

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/argoproj/argo-cd/v3/cmd/util"
	"github.com/argoproj/argo-cd/v3/common"
	"github.com/argoproj/argo-cd/v3/util/errors"
	"github.com/argoproj/argo-cd/v3/util/git"
)

// NewCommand returns the argocd-ssh-proxy command. ssh runs it as its ProxyCommand for SSH
// repositories that have a SOCKS5 proxy configured (see git.SSHCreds): it connects to the Git
// server through the proxy named by the ARGOCD_SSH_PROXY_URL environment variable and relays the
// connection over stdin and stdout. It writes nothing else to stdout, which carries the SSH
// connection; errors go to stderr, where ssh shows them.
func NewCommand() *cobra.Command {
	command := cobra.Command{
		Use:               common.CommandSSHProxy + " HOST PORT",
		Short:             "Argo CD SSH proxy command, connecting to a Git server through a SOCKS5 proxy",
		DisableAutoGenTag: true,
		RunE: func(c *cobra.Command, args []string) error {
			if len(args) != 2 {
				return exitError(fmt.Errorf("expected 2 arguments (host and port), got %d", len(args)))
			}
			proxyURL := os.Getenv(git.SSHProxyURLEnv)
			if proxyURL == "" {
				return exitError(fmt.Errorf("%s is not set", git.SSHProxyURLEnv))
			}
			if err := git.ProxySSHConnection(c.Context(), proxyURL, args[0], args[1], os.Stdin, os.Stdout); err != nil {
				return exitError(err)
			}
			return nil
		},
	}
	// main writes any error that is not an ExitError to stdout, where it would corrupt the SSH
	// connection, so cobra's flag parsing errors are wrapped too.
	command.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		return exitError(err)
	})

	return &command
}

// exitError wraps err so that main logs it to stderr instead of writing it to stdout.
func exitError(err error) error {
	return util.NewExitError(errors.ErrorGeneric, err.Error())
}
