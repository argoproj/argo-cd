package commands

import (
	"bytes"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	passwordutil "github.com/argoproj/argo-cd/v3/util/password"
)

func TestGeneratePBKDF2Password(t *testing.T) {
	pbkdf2Cmd := NewPBKDF2Cmd()
	pbkdf2Cmd.SetArgs([]string{"--password", "abc"})

	output := new(bytes.Buffer)
	pbkdf2Cmd.SetOut(output)

	err := pbkdf2Cmd.Execute()
	require.NoError(t, err)

	hash := output.String()
	assert.Contains(t, hash, "pbkdf2-sha256$v1$")

	hasher := passwordutil.PBKDF2PasswordHasher{}
	assert.True(t, hasher.VerifyPassword("abc", hash))
}

func TestGeneratePBKDF2PasswordWithStdin(t *testing.T) {
	oldStdin := os.Stdin
	defer func() {
		os.Stdin = oldStdin
	}()

	input := bytes.NewBufferString("abc\n")
	r, w, err := os.Pipe()
	require.NoError(t, err)

	_, err = w.Write(input.Bytes())
	require.NoError(t, err)
	require.NoError(t, w.Close())

	os.Stdin = r

	pbkdf2Cmd := NewPBKDF2Cmd()
	pbkdf2Cmd.SetArgs([]string{})

	output := new(bytes.Buffer)
	pbkdf2Cmd.SetOut(output)

	err = pbkdf2Cmd.Execute()
	require.NoError(t, err)

	hasher := passwordutil.PBKDF2PasswordHasher{}
	assert.True(t, hasher.VerifyPassword("abc", output.String()))
}
