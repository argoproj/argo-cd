package util

import (
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	appsv1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
)

func TestApplyDepthFlag(t *testing.T) {
	newCmd := func() *cobra.Command {
		cmd := &cobra.Command{}
		cmd.Flags().Int64("depth", 0, DepthFlagHelp)
		return cmd
	}

	t.Run("omitted flag sends no depth", func(t *testing.T) {
		cmd := newCmd()
		require.NoError(t, cmd.ParseFlags(nil))
		var depth *int64
		require.NoError(t, ApplyDepthFlag(cmd, &depth))
		require.Nil(t, depth)
	})

	t.Run("zero is stored and does not count as unset pointer", func(t *testing.T) {
		cmd := newCmd()
		require.NoError(t, cmd.ParseFlags([]string{"--depth", "0"}))
		var depth *int64
		require.NoError(t, ApplyDepthFlag(cmd, &depth))
		require.NotNil(t, depth)
		require.Equal(t, int64(0), *depth)
		require.False(t, appsv1.DepthOverridesTemplate(depth))
	})

	t.Run("positive depth is stored", func(t *testing.T) {
		cmd := newCmd()
		require.NoError(t, cmd.ParseFlags([]string{"--depth", "3"}))
		var depth *int64
		require.NoError(t, ApplyDepthFlag(cmd, &depth))
		require.NotNil(t, depth)
		require.Equal(t, int64(3), *depth)
	})

	t.Run("full clone sentinel is accepted", func(t *testing.T) {
		cmd := newCmd()
		require.NoError(t, cmd.ParseFlags([]string{"--depth", "-1"}))
		var depth *int64
		require.NoError(t, ApplyDepthFlag(cmd, &depth))
		require.NotNil(t, depth)
		require.Equal(t, appsv1.DepthFullClone, *depth)
		require.Equal(t, int64(0), appsv1.CloneDepth(depth))
	})

	t.Run("other negative values are rejected", func(t *testing.T) {
		cmd := newCmd()
		require.NoError(t, cmd.ParseFlags([]string{"--depth", "-2"}))
		var depth *int64
		err := ApplyDepthFlag(cmd, &depth)
		require.Error(t, err)
		require.Contains(t, err.Error(), "--depth")
		require.Nil(t, depth)
	})
}
