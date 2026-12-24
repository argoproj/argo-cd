package fixture

import (
	"context"
	"os"
	"os/exec"
	"strings"

	argoexec "github.com/argoproj/argo-cd/v3/util/exec"
)

func Run(workDir, name string, args ...string) (string, error) {
	return RunWithStdin("", workDir, name, args...)
}

func RunWithStdin(stdin, workDir, name string, args ...string) (string, error) {
	return runWithStdin(stdin, workDir, name, argoexec.CmdOpts{}, args...)
}

func runWithStdin(stdin, workDir, name string, opts argoexec.CmdOpts, args ...string) (string, error) {
	cmd := exec.CommandContext(context.Background(), name, args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	cmd.Env = os.Environ()
	cmd.Dir = workDir

	return argoexec.RunCommandExt(cmd, opts)
}
