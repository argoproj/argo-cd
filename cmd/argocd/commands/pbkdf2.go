package commands

import (
	"fmt"
	"log"

	"github.com/spf13/cobra"

	"github.com/argoproj/argo-cd/v3/util/cli"
	passwordutil "github.com/argoproj/argo-cd/v3/util/password"
)

// NewPBKDF2Cmd represents the PBKDF2 command.
func NewPBKDF2Cmd() *cobra.Command {
	var password string

	pbkdf2Cmd := &cobra.Command{
		Use:   "pbkdf2",
		Short: "Generate PBKDF2-SHA256 hash for any password",
		Example: `# Generate PBKDF2-SHA256 hash for any password
argocd account pbkdf2 --password YOUR_PASSWORD

# Prompt for password input
argocd account pbkdf2

# Read password from stdin
echo -e "password" | argocd account pbkdf2`,
		Run: func(cmd *cobra.Command, _ []string) {
			password = cli.PromptPassword(password)

			hash, err := (passwordutil.PBKDF2PasswordHasher{}).HashPassword(password)
			if err != nil {
				log.Fatalf("Failed to generate PBKDF2 hash: %v", err)
			}

			fmt.Fprint(cmd.OutOrStdout(), hash)
		},
	}

	pbkdf2Cmd.Flags().StringVar(&password, "password", "", "Password for which PBKDF2-SHA256 hash is generated")

	return pbkdf2Cmd
}
