package settings

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argoproj/argo-cd/v3/util/crypto"
)

func TestServerEncryptionKey(t *testing.T) {
	signature := []byte("0123456789abcdef0123456789abcdef")

	// Without FIPS mode the key is unchanged, so existing encrypted data stays readable.
	legacy, err := crypto.KeyFromPassphrase(string(signature))
	require.NoError(t, err)
	key, err := serverEncryptionKey(signature, false)
	require.NoError(t, err)
	assert.Equal(t, legacy, key)

	// In FIPS mode the key comes from HKDF-SHA256.
	hkdfKey, err := crypto.KeyFromSecret(signature, serverEncryptionKeyInfo)
	require.NoError(t, err)
	fipsKey, err := serverEncryptionKey(signature, true)
	require.NoError(t, err)
	assert.Equal(t, hkdfKey, fipsKey)
	assert.Len(t, fipsKey, 32)
	assert.NotEqual(t, legacy, fipsKey)

	// The FIPS key encrypts and decrypts.
	encrypted, err := crypto.Encrypt([]byte("state"), fipsKey)
	require.NoError(t, err)
	decrypted, err := crypto.Decrypt(encrypted, fipsKey)
	require.NoError(t, err)
	assert.Equal(t, "state", string(decrypted))
}
