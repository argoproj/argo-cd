package webhook

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testGARAudience       = "https://argocd.example.com/api/webhook"
	testGARServiceAccount = "pubsub-push@my-project.iam.gserviceaccount.com"
)

type garTestEnv struct {
	key    *rsa.PrivateKey
	parser *garParser
}

func newGARTestEnv(t *testing.T) *garTestEnv {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	verifier := oidc.NewVerifier(googleIssuer, &oidc.StaticKeySet{PublicKeys: []crypto.PublicKey{&key.PublicKey}}, &oidc.Config{
		ClientID:             testGARAudience,
		SupportedSigningAlgs: []string{oidc.RS256},
	})
	return &garTestEnv{
		key:    key,
		parser: &garParser{audience: testGARAudience, serviceAccount: testGARServiceAccount, verifier: verifier},
	}
}

type garTokenOpts struct {
	issuer        string
	audience      string
	email         string
	emailVerified bool
	expiry        time.Duration
}

func defaultGARTokenOpts() garTokenOpts {
	return garTokenOpts{
		issuer:        googleIssuer,
		audience:      testGARAudience,
		email:         testGARServiceAccount,
		emailVerified: true,
		expiry:        time.Hour,
	}
}

func (e *garTestEnv) token(t *testing.T, o garTokenOpts) string {
	t.Helper()
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: e.key}, (&jose.SignerOptions{}).WithType("JWT"))
	require.NoError(t, err)
	base := jwt.Claims{
		Issuer:   o.issuer,
		Subject:  "1234567890",
		Audience: jwt.Audience{o.audience},
		Expiry:   jwt.NewNumericDate(time.Now().Add(o.expiry)),
		IssuedAt: jwt.NewNumericDate(time.Now()),
	}
	extra := map[string]any{"email": o.email, "email_verified": o.emailVerified}
	raw, err := jwt.Signed(signer).Claims(base).Claims(extra).Serialize()
	require.NoError(t, err)
	return raw
}

func garBody(t *testing.T, msg string) string {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"message": map[string]any{
			"data":      base64.StdEncoding.EncodeToString([]byte(msg)),
			"messageId": "1",
		},
		"subscription": "projects/my-project/subscriptions/argocd",
	})
	require.NoError(t, err)
	return string(body)
}

func garRequest(t *testing.T, method, body, authorization string) *http.Request {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), method, "/api/webhook?type=gar", strings.NewReader(body))
	if authorization != "" {
		r.Header.Set("Authorization", authorization)
	}
	return r
}

func TestGARParser_CanHandle(t *testing.T) {
	tests := []struct {
		name     string
		audience string
		sa       string
		url      string
		expected bool
	}{
		{"configured and type=gar", testGARAudience, testGARServiceAccount, "/api/webhook?type=gar", true},
		{"no type parameter", testGARAudience, testGARServiceAccount, "/api/webhook", false},
		{"other type", testGARAudience, testGARServiceAccount, "/api/webhook?type=dockerhub", false},
		{"audience missing", "", testGARServiceAccount, "/api/webhook?type=gar", false},
		{"service account missing", testGARAudience, "", "/api/webhook?type=gar", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := newGARParser(tt.audience, tt.sa)
			assert.Equal(t, tt.expected, p.CanHandle(httptest.NewRequestWithContext(t.Context(), http.MethodPost, tt.url, http.NoBody)))
		})
	}
}

func TestGARParser_Parse(t *testing.T) {
	env := newGARTestEnv(t)
	valid := "Bearer " + env.token(t, defaultGARTokenOpts())

	tests := []struct {
		name       string
		msg        string
		expectSkip bool
		expected   *RegistryEvent
	}{
		{
			name: "tag insert",
			msg:  `{"action":"INSERT","digest":"us-docker.pkg.dev/my-project/my-repo/app@sha256:abc","tag":"us-docker.pkg.dev/my-project/my-repo/app:1.2.3"}`,
			expected: &RegistryEvent{
				RegistryURL: "us-docker.pkg.dev",
				Repository:  "my-project/my-repo/app",
				Tag:         "1.2.3",
			},
		},
		{
			name: "nested image path",
			msg:  `{"action":"INSERT","digest":"europe-west1-docker.pkg.dev/p/r/charts/app@sha256:abc","tag":"europe-west1-docker.pkg.dev/p/r/charts/app:v1"}`,
			expected: &RegistryEvent{
				RegistryURL: "europe-west1-docker.pkg.dev",
				Repository:  "p/r/charts/app",
				Tag:         "v1",
			},
		},
		{
			name:       "digest-only insert is skipped",
			msg:        `{"action":"INSERT","digest":"us-docker.pkg.dev/p/r/app@sha256:abc"}`,
			expectSkip: true,
		},
		{
			name:       "delete is skipped",
			msg:        `{"action":"DELETE","digest":"us-docker.pkg.dev/p/r/app@sha256:abc","tag":"us-docker.pkg.dev/p/r/app:1.0"}`,
			expectSkip: true,
		},
		{name: "tag without separator", msg: `{"action":"INSERT","tag":"us-docker.pkg.dev/p/r/app"}`, expectSkip: true},
		{name: "tag with empty value", msg: `{"action":"INSERT","tag":"us-docker.pkg.dev/p/r/app:"}`, expectSkip: true},
		{name: "tag without repository", msg: `{"action":"INSERT","tag":"us-docker.pkg.dev/:1.0"}`, expectSkip: true},
		{name: "registry port is not a tag", msg: `{"action":"INSERT","tag":"localhost:5000/app"}`, expectSkip: true},
		{name: "message data is not JSON", msg: `not json`, expectSkip: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			payload, err := env.parser.Parse(garRequest(t, http.MethodPost, garBody(t, tt.msg), valid))
			require.NoError(t, err)
			if tt.expectSkip {
				assert.Nil(t, payload)
				return
			}
			assert.Equal(t, tt.expected, payload)
		})
	}

	// Pub/Sub redelivers anything that is not acknowledged, so unparsable requests are
	// answered with 200 and not queued.
	for name, body := range map[string]string{
		"envelope is not JSON":       "nope",
		"payload unwrapping enabled": `{"action":"INSERT","tag":"us-docker.pkg.dev/p/r/app:1.0"}`,
	} {
		t.Run(name, func(t *testing.T) {
			queue := make(chan any, 1)
			rec := httptest.NewRecorder()
			HandleRequest(rec, garRequest(t, http.MethodPost, body, valid), []Extractor{env.parser}, 1<<20, queue)
			assert.Equal(t, http.StatusOK, rec.Code)
			assert.Empty(t, queue)
		})
	}

	t.Run("non-POST method", func(t *testing.T) {
		_, err := env.parser.Parse(garRequest(t, http.MethodGet, "", valid))
		require.Error(t, err)
	})
}

func TestGARParser_Authentication(t *testing.T) {
	env := newGARTestEnv(t)
	body := garBody(t, `{"action":"INSERT","tag":"us-docker.pkg.dev/p/r/app:1.0"}`)

	otherKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	foreign := &garTestEnv{key: otherKey}

	with := func(mod func(*garTokenOpts)) string {
		o := defaultGARTokenOpts()
		mod(&o)
		return "Bearer " + env.token(t, o)
	}

	tests := []struct {
		name          string
		authorization string
		expectOK      bool
	}{
		{"valid token", with(func(*garTokenOpts) {}), true},
		{"no Authorization header", "", false},
		{"not a bearer token", "Basic abc", false},
		{"empty bearer token", "Bearer ", false},
		{"garbage token", "Bearer abc.def.ghi", false},
		{"signed by an unknown key", "Bearer " + foreign.token(t, defaultGARTokenOpts()), false},
		{"wrong audience", with(func(o *garTokenOpts) { o.audience = "https://evil.example.com" }), false},
		{"wrong issuer", with(func(o *garTokenOpts) { o.issuer = "https://evil.example.com" }), false},
		{"expired", with(func(o *garTokenOpts) { o.expiry = -time.Hour }), false},
		{"other service account", with(func(o *garTokenOpts) { o.email = "attacker@evil.iam.gserviceaccount.com" }), false},
		{"unverified email", with(func(o *garTokenOpts) { o.emailVerified = false }), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			payload, err := env.parser.Parse(garRequest(t, http.MethodPost, body, tt.authorization))
			if tt.expectOK {
				require.NoError(t, err)
				assert.NotNil(t, payload)
				return
			}
			require.ErrorIs(t, err, ErrSecretVerificationFailed)
			assert.Nil(t, payload)
		})
	}
}

func TestGARParser_HandleRequest(t *testing.T) {
	env := newGARTestEnv(t)
	queue := make(chan any, 1)

	rec := httptest.NewRecorder()
	r := garRequest(t, http.MethodPost, garBody(t, `{"action":"INSERT","tag":"us-docker.pkg.dev/p/r/app:1.0"}`), "Bearer "+env.token(t, defaultGARTokenOpts()))
	HandleRequest(rec, r, []Extractor{env.parser}, 1<<20, queue)
	assert.Equal(t, http.StatusOK, rec.Code)
	require.Len(t, queue, 1)
	assert.Equal(t, &RegistryEvent{RegistryURL: "us-docker.pkg.dev", Repository: "p/r/app", Tag: "1.0"}, <-queue)

	rec = httptest.NewRecorder()
	r = garRequest(t, http.MethodPost, garBody(t, `{"action":"INSERT","tag":"us-docker.pkg.dev/p/r/app:1.0"}`), "")
	HandleRequest(rec, r, []Extractor{env.parser}, 1<<20, queue)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.Empty(t, queue)
}
