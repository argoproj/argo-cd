package commands

import (
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	cmdutil "github.com/argoproj/argo-cd/v3/cmd/util"
	argocdclient "github.com/argoproj/argo-cd/v3/pkg/apiclient"
	appsv1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
)

func TestRepoAndRepoCredsDepthFlag(t *testing.T) {
	commands := []struct {
		name string
		new  func() *cobra.Command
	}{
		{name: "repo add", new: func() *cobra.Command { return NewRepoAddCommand(&argocdclient.ClientOptions{}) }},
		{name: "repocreds add", new: func() *cobra.Command { return NewRepoCredsAddCommand(&argocdclient.ClientOptions{}) }},
	}

	for _, tc := range commands {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("omitted flag sends no depth", func(t *testing.T) {
				cmd := tc.new()
				require.NoError(t, cmd.ParseFlags(nil))
				var depth *int64
				require.NoError(t, cmdutil.ApplyDepthFlag(cmd, &depth))
				require.Nil(t, depth)
			})

			t.Run("negative depth other than full clone is rejected", func(t *testing.T) {
				cmd := tc.new()
				require.NoError(t, cmd.ParseFlags([]string{"--depth", "-2"}))
				var depth *int64
				err := cmdutil.ApplyDepthFlag(cmd, &depth)
				require.Error(t, err)
				require.Nil(t, depth)
			})

			t.Run("full clone sentinel is accepted", func(t *testing.T) {
				cmd := tc.new()
				require.NoError(t, cmd.ParseFlags([]string{"--depth", "-1"}))
				var depth *int64
				require.NoError(t, cmdutil.ApplyDepthFlag(cmd, &depth))
				require.NotNil(t, depth)
				require.Equal(t, appsv1.DepthFullClone, *depth)
			})
		})
	}
}

func TestRepoCredsAddRejectsInvalidDepth(t *testing.T) {
	cmd := NewRepoCredsAddCommand(&argocdclient.ClientOptions{})
	cmd.SetArgs([]string{"https://example.com/repo.git", "--depth", "-2"})
	err := cmd.Execute()
	require.Error(t, err)
	require.Contains(t, err.Error(), "--depth")
}
