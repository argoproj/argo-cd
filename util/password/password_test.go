package password

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testPasswordHasher(t *testing.T, h PasswordHasher) {
	t.Helper()
	// Use the default work factor
	const (
		defaultPassword = "Hello, world!"
		pollution       = "extradata12345"
	)
	hashedPassword, _ := h.HashPassword(defaultPassword)
	assert.True(t, h.VerifyPassword(defaultPassword, hashedPassword), "Password %q should have validated against hash %q", defaultPassword, hashedPassword)
	assert.False(t, h.VerifyPassword(defaultPassword, pollution+hashedPassword), "Password %q should NOT have validated against hash %q", defaultPassword, pollution+hashedPassword)
}

func TestBcryptPasswordHasher(t *testing.T) {
	t.Parallel()
	// Use the default work factor
	h := BcryptPasswordHasher{0}
	testPasswordHasher(t, h)
}

func TestPBKDF2PasswordHasher(t *testing.T) {
	t.Parallel()

	h := PBKDF2PasswordHasher{}

	testPasswordHasher(t, h)

	hashedPassword1, err := h.HashPassword("Hello, world!")
	require.NoError(t, err)

	hashedPassword2, err := h.HashPassword("Hello, world!")
	require.NoError(t, err)

	assert.NotEqual(t, hashedPassword1, hashedPassword2, "Password hashes should use different salts")
	assert.True(t, h.VerifyPassword("Hello, world!", hashedPassword1))
	assert.False(t, h.VerifyPassword("wrong password", hashedPassword1))

	assert.False(t, h.VerifyPassword("Hello, world!", "invalid"))
	assert.False(t, h.VerifyPassword("Hello, world!", "pbkdf2-sha256$v1$1$invalid$invalid"))

	validSalt := "AAAAAAAAAAAAAAAAAAAAAA"

	assert.False(t, h.VerifyPassword(
		"Hello, world!",
		"pbkdf2-sha256$v1$599999$"+validSalt+"$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
	))

	assert.False(t, h.VerifyPassword(
		"Hello, world!",
		"pbkdf2-sha256$v1$"+strconv.Itoa(pbkdf2Iterations)+"$"+validSalt+"$not-valid-base64!!!",
	))

	assert.False(t, h.VerifyPassword(
		"Hello, world!",
		"pbkdf2-sha256$v1$"+strconv.Itoa(pbkdf2Iterations)+"$"+validSalt+"$c2FsdA",
	))
}

func TestPasswordHasherSelectionForFIPSMode(t *testing.T) {
	t.Parallel()
	const pass = "Hello, world!"
	tests := []struct {
		name            string
		fips            bool
		preferredHasher PasswordHasher
		fallbackHasher  PasswordHasher
	}{
		{
			name:            "FIPS enabled",
			fips:            true,
			preferredHasher: PBKDF2PasswordHasher{},
			fallbackHasher:  BcryptPasswordHasher{},
		},
		{
			name:            "FIPS disabled",
			fips:            false,
			preferredHasher: BcryptPasswordHasher{},
			fallbackHasher:  PBKDF2PasswordHasher{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			hashers := preferredHashers(tt.fips)

			require.Len(t, hashers, 2)
			require.IsType(t, tt.preferredHasher, hashers[0])
			require.IsType(t, tt.fallbackHasher, hashers[1])

			preferredHash, err := hashPasswordWithHashers(pass, hashers)
			require.NoError(t, err)

			valid, stale := verifyPasswordWithHashers(pass, preferredHash, hashers)
			assert.True(t, valid)
			assert.False(t, stale)

			fallbackHash, err := tt.fallbackHasher.HashPassword(pass)
			require.NoError(t, err)

			valid, stale = verifyPasswordWithHashers(pass, fallbackHash, hashers)
			assert.True(t, valid)
			assert.True(t, stale)
		})
	}
}

func TestDummyPasswordHasher(t *testing.T) {
	t.Parallel()
	h := DummyPasswordHasher{}
	testPasswordHasher(t, h)
}

func TestPasswordHashing(t *testing.T) {
	t.Parallel()
	const (
		defaultPassword = "Hello, world!"
		blankPassword   = ""
	)
	hashers := []PasswordHasher{
		BcryptPasswordHasher{0},
		DummyPasswordHasher{},
	}

	hashedPassword, _ := hashPasswordWithHashers(defaultPassword, hashers)
	valid, stale := verifyPasswordWithHashers(defaultPassword, hashedPassword, hashers)
	assert.True(t, valid, "Password %q should have validated against hash %q", defaultPassword, hashedPassword)
	assert.False(t, stale, "Password %q should not have been marked stale against hash %q", defaultPassword, hashedPassword)
	valid, stale = verifyPasswordWithHashers(defaultPassword, defaultPassword, hashers)
	assert.True(t, valid, "Password %q should have validated against itself with dummy hasher", defaultPassword)
	assert.True(t, stale, "Password %q should have been acknowledged stale against itself with dummy hasher", defaultPassword)

	hashedPassword, err := hashPasswordWithHashers(blankPassword, hashers)
	require.Error(t, err, "Blank password should have produced error, rather than hash %q", hashedPassword)

	valid, _ = verifyPasswordWithHashers(blankPassword, "", hashers)
	assert.False(t, valid, "Blank password should have failed verification")
}
