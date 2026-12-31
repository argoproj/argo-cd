package sourceintegrity

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/util/git"
	gitmocks "github.com/argoproj/argo-cd/v3/util/git/mocks"
	utilTest "github.com/argoproj/argo-cd/v3/util/test"
)

// stubPrimaryKeyLookup replaces the keyring-backed primary key resolution with the
// given function for the duration of the test, keeping unit tests from shelling out to gpg.
func stubPrimaryKeyLookup(t *testing.T, fn func(signingKeyID string) (string, error)) {
	t.Helper()
	prev := lookupPrimaryKeyID
	lookupPrimaryKeyID = fn
	t.Cleanup(func() { lookupPrimaryKeyID = prev })
}

func Test_IsGPGEnabled(t *testing.T) {
	t.Run("true", func(t *testing.T) {
		t.Setenv("ARGOCD_GPG_ENABLED", "true")
		assert.True(t, IsGPGEnabled())
	})

	t.Run("false", func(t *testing.T) {
		t.Setenv("ARGOCD_GPG_ENABLED", "false")
		assert.False(t, IsGPGEnabled())
	})

	t.Run("empty", func(t *testing.T) {
		t.Setenv("ARGOCD_GPG_ENABLED", "")
		assert.True(t, IsGPGEnabled())
	})
}

// resetGPGDisabledWarning makes the next lookup with GPG turned off log its warning again.
func resetGPGDisabledWarning(t *testing.T) {
	t.Helper()
	gpgDisabledWarned.Store(false)
	t.Cleanup(func() { gpgDisabledWarned.Store(false) })
}

func gpgPolicySourceIntegrity(mode v1alpha1.SourceIntegrityGitPolicyGPGMode) *v1alpha1.SourceIntegrity {
	return &v1alpha1.SourceIntegrity{Git: &v1alpha1.SourceIntegrityGit{Policies: []*v1alpha1.SourceIntegrityGitPolicy{{
		Repos: []v1alpha1.SourceIntegrityGitPolicyRepo{{URL: "*"}},
		GPG: &v1alpha1.SourceIntegrityGitPolicyGPG{
			Mode: mode,
			Keys: []string{"SOME_KEY_ID"},
		},
	}}}}
}

func Test_GPGDisabledLogging(t *testing.T) {
	t.Setenv("ARGOCD_GPG_ENABLED", "false")
	resetGPGDisabledWarning(t)

	si := gpgPolicySourceIntegrity(v1alpha1.SourceIntegrityGitPolicyGPGModeStrict)

	logger := utilTest.LogHook{}
	logrus.AddHook(&logger)
	t.Cleanup(logger.CleanupHook)

	fun := lookupGit(si, "https://github.com/argoproj/argo-cd.git")
	assert.Equal(t, []string{"SourceIntegrity criteria for git+gpg declared, but it is turned off by ARGOCD_GPG_ENABLED"}, logger.GetEntries())
	assert.Nil(t, fun)

	// No logs on the second call, and still no check
	logger.Entries = []logrus.Entry{}
	fun = lookupGit(si, "https://github.com/argoproj/argo-cd-ext.git")
	assert.Equal(t, []string{}, logger.GetEntries())
	assert.Nil(t, fun)
}

func Test_GPGDisabledSkipsEveryLookup(t *testing.T) {
	t.Setenv("ARGOCD_GPG_ENABLED", "false")
	resetGPGDisabledWarning(t)

	repoURL := "https://github.com/argoproj/argo-cd.git"
	source := v1alpha1.ApplicationSource{RepoURL: repoURL}

	for _, mode := range []v1alpha1.SourceIntegrityGitPolicyGPGMode{
		v1alpha1.SourceIntegrityGitPolicyGPGModeHead,
		v1alpha1.SourceIntegrityGitPolicyGPGModeStrict,
	} {
		t.Run(string(mode), func(t *testing.T) {
			si := gpgPolicySourceIntegrity(mode)
			for i := range 3 {
				assert.Nil(t, lookupGit(si, repoURL), "lookup %d", i)
				assert.False(t, HasCriteria(si, source), "lookup %d", i)

				gitClient := gitmocks.NewClient(t)
				gitClient.EXPECT().RepoURL().Return(repoURL)
				result, legacy, err := VerifyGit(t.Context(), si, gitClient, "abc123")
				require.NoError(t, err, "lookup %d", i)
				assert.Nil(t, result, "lookup %d", i)
				assert.Empty(t, legacy, "lookup %d", i)
			}
		})
	}
}

func Test_GPGDisabledSkipsLegacySignatureKeys(t *testing.T) {
	t.Setenv("ARGOCD_GPG_ENABLED", "false")
	resetGPGDisabledWarning(t)

	proj := &v1alpha1.AppProject{Spec: v1alpha1.AppProjectSpec{
		SignatureKeys: []v1alpha1.SignatureKey{{KeyID: "SOME_KEY_ID"}}, // nolint:staticcheck
	}}
	source := v1alpha1.ApplicationSource{RepoURL: "https://github.com/argoproj/argo-cd.git"}

	for i := range 3 {
		si := proj.EffectiveSourceIntegrity()
		assert.Nil(t, lookupGit(si, source.RepoURL), "lookup %d", i)
		assert.False(t, HasCriteria(si, source), "lookup %d", i)
	}
}

func Test_GPGDisabledConcurrentLookups(t *testing.T) {
	t.Setenv("ARGOCD_GPG_ENABLED", "false")
	resetGPGDisabledWarning(t)

	si := gpgPolicySourceIntegrity(v1alpha1.SourceIntegrityGitPolicyGPGModeHead)

	logger := utilTest.LogHook{}
	logrus.AddHook(&logger)
	t.Cleanup(logger.CleanupHook)

	const workers = 16
	results := make([]gitFunc, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			results[i] = lookupGit(si, fmt.Sprintf("https://github.com/argoproj/repo-%d.git", i))
		})
	}
	wg.Wait()

	for i, fun := range results {
		assert.Nil(t, fun, "lookup %d", i)
	}
	assert.Equal(t, []string{"SourceIntegrity criteria for git+gpg declared, but it is turned off by ARGOCD_GPG_ENABLED"}, logger.GetEntries())
}

func Test_GPGEnabledReturnsCheck(t *testing.T) {
	t.Setenv("ARGOCD_GPG_ENABLED", "true")
	resetGPGDisabledWarning(t)

	si := gpgPolicySourceIntegrity(v1alpha1.SourceIntegrityGitPolicyGPGModeHead)
	for i := range 3 {
		assert.NotNil(t, lookupGit(si, "https://github.com/argoproj/argo-cd.git"), "lookup %d", i)
	}
}

func TestGPGUnknownMode(t *testing.T) {
	gitClient := &gitmocks.Client{}
	gitClient.EXPECT().GetRevisionType(mock.Anything, mock.Anything).Return("foo", nil)
	gitClient.EXPECT().CommitSHA(mock.Anything).Return("DEADBEEF", nil)

	s := &v1alpha1.SourceIntegrityGitPolicyGPG{Mode: "foobar", Keys: []string{}}
	result, _, err := verifyGPG(t.Context(), s, gitClient, "https://github.com/argoproj/argo-cd.git")
	require.ErrorContains(t, err, `unknown GPG mode "foobar" configured for GIT source integrity`)
	assert.Nil(t, result)
}

func TestNullOrEmptyDoesNothing(t *testing.T) {
	repoURL := "https://github.com/argoproj/argo-cd"
	applicationSource := v1alpha1.ApplicationSource{RepoURL: repoURL}

	gitClient := &gitmocks.Client{}
	gitClient.EXPECT().RepoURL().Return(repoURL)

	tests := []struct {
		name   string
		si     *v1alpha1.SourceIntegrity
		logged []string
	}{
		{
			name:   "nil",
			si:     nil,
			logged: []string{},
		},
		{
			name:   "No GIT",
			si:     &v1alpha1.SourceIntegrity{}, // No Git or alternative specified
			logged: []string{},
		},
		{
			name:   "No matching policy",
			si:     &v1alpha1.SourceIntegrity{Git: &v1alpha1.SourceIntegrityGit{}}, // No policies configured here
			logged: []string{},
		},
		{
			name: "Matching policy does nothing",
			si: &v1alpha1.SourceIntegrity{Git: &v1alpha1.SourceIntegrityGit{Policies: []*v1alpha1.SourceIntegrityGitPolicy{{
				Repos: []v1alpha1.SourceIntegrityGitPolicyRepo{{URL: "*"}},
				// No GPG or alternative specified
			}}}},
			logged: []string{"No verification configured for SourceIntegrity policy for [{URL:*}]"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logger := utilTest.LogHook{}
			logrus.AddHook(&logger)
			t.Cleanup(logger.CleanupHook)

			assert.False(t, HasCriteria(tt.si, applicationSource))
			assert.Equal(t, tt.logged, logger.GetEntries())
		})
	}
}

func TestPolicyMatching(t *testing.T) {
	onlyExcluded := &v1alpha1.SourceIntegrityGitPolicy{
		Repos: []v1alpha1.SourceIntegrityGitPolicyRepo{
			{URL: "!https://test.example.com/group/*"},
		},
		GPG: &v1alpha1.SourceIntegrityGitPolicyGPG{
			Mode: v1alpha1.SourceIntegrityGitPolicyGPGModeHead,
		},
	}
	group := &v1alpha1.SourceIntegrityGitPolicy{
		Repos: []v1alpha1.SourceIntegrityGitPolicyRepo{
			{URL: "https://github.com/group/*"},
			{URL: "!https://github.com/group/*-legacy.git"},
			{URL: "!https://github.com/group/*-critical.git"},
		},
		GPG: &v1alpha1.SourceIntegrityGitPolicyGPG{
			Mode: v1alpha1.SourceIntegrityGitPolicyGPGModeHead,
		},
	}
	legacy := &v1alpha1.SourceIntegrityGitPolicy{
		Repos: []v1alpha1.SourceIntegrityGitPolicyRepo{
			{URL: "https://github.com/group/*-legacy.git"},
		},
		GPG: &v1alpha1.SourceIntegrityGitPolicyGPG{
			Mode: v1alpha1.SourceIntegrityGitPolicyGPGModeNone,
		},
	}
	critical := &v1alpha1.SourceIntegrityGitPolicy{
		Repos: []v1alpha1.SourceIntegrityGitPolicyRepo{
			{URL: "https://github.com/group/*-critical.git"},
		},
		GPG: &v1alpha1.SourceIntegrityGitPolicyGPG{
			Mode: v1alpha1.SourceIntegrityGitPolicyGPGModeStrict,
		},
	}
	// collides with group
	duplicated := &v1alpha1.SourceIntegrityGitPolicy{
		Repos: []v1alpha1.SourceIntegrityGitPolicyRepo{
			{URL: "https://github.com/group/duplicated.git"},
		},
		GPG: &v1alpha1.SourceIntegrityGitPolicyGPG{
			Mode: v1alpha1.SourceIntegrityGitPolicyGPGModeHead,
		},
	}
	sig := &v1alpha1.SourceIntegrityGit{
		Policies: []*v1alpha1.SourceIntegrityGitPolicy{group, legacy, critical, duplicated, onlyExcluded},
	}

	p := func(ps ...*v1alpha1.SourceIntegrityGitPolicy) []*v1alpha1.SourceIntegrityGitPolicy { return ps }
	testCases := []struct {
		repo             string
		expectedPolicies []*v1alpha1.SourceIntegrityGitPolicy
		expectedLogs     []string
		expectedNoFunc   bool
	}{
		{
			repo:             "https://github.com/group/head.git",
			expectedPolicies: p(group),
			expectedLogs:     []string{},
		},
		{
			repo:             "https://github.com/group/foo-legacy.git",
			expectedPolicies: p(legacy),
			// No criteria is declared, so nothing is verified
			expectedLogs:   []string{"No verification configured for SourceIntegrity policy for [{URL:https://github.com/group/*-legacy.git}]"},
			expectedNoFunc: true,
		},
		{
			repo:             "https://github.com/group/bar-critical.git",
			expectedPolicies: p(critical),
			expectedLogs:     []string{},
		},
		{
			repo:             "https://github.com/group/duplicated.git",
			expectedPolicies: p(group, duplicated),
			expectedLogs:     []string{"multiple (2) git source integrity policies found for repo URL: https://github.com/group/duplicated.git"},
		},
		{
			repo:             "https://gitlab.com/foo/bar.git",
			expectedPolicies: p(),
			expectedLogs:     []string{"No git source integrity policies found for repo URL: https://gitlab.com/foo/bar.git"},
			expectedNoFunc:   true,
		},
		{
			// policy with only excluded url patterns should not match anything
			repo:             "https://anything.example.com/group/head.git",
			expectedPolicies: p(),
			expectedLogs:     []string{"No git source integrity policies found for repo URL: https://anything.example.com/group/head.git"},
			expectedNoFunc:   true,
		},
	}

	for _, tt := range testCases {
		t.Run(tt.repo, func(t *testing.T) {
			actual := FindMatchingGitPolicies(sig, tt.repo)

			assert.Equal(t, tt.expectedPolicies, actual)

			hook := utilTest.NewLogHook(logrus.InfoLevel)
			logrus.AddHook(hook)
			defer hook.CleanupHook()
			si := &v1alpha1.SourceIntegrity{Git: sig}
			forGitFunc := lookupGit(si, tt.repo)
			if tt.expectedNoFunc {
				assert.Nil(t, forGitFunc)
			} else {
				assert.NotNil(t, forGitFunc)
			}
			assert.Equal(t, tt.expectedLogs, hook.GetEntries())
		})
	}
}

// Verify that when a user has configured the full fingerprint, it is still accepted
func TestComparingWithGPGFingerprint(t *testing.T) {
	const shortKey = "D56C4FCA57A46444"
	const fingerprint = "01234567890123456789abcd" + shortKey
	require.True(t, IsShortKeyID(shortKey))
	require.True(t, IsLongKeyID(fingerprint))

	gitClient := &gitmocks.Client{}
	gitClient.EXPECT().LsSignatures(mock.Anything, mock.Anything, mock.Anything).Return(
		[]git.RevisionSignatureInfo{{
			Revision: "1.0", VerificationResult: git.GPGVerificationResultGood, SignatureKeyID: shortKey, Date: "ignored", AuthorIdentity: "ignored",
		}},
		fmt.Sprintf(`gpg: Signature made Wed Feb 26 23:22:34 2020 CET
gpg:                using RSA key %s
gpg: Good signature from "test user <testuser@example.com>" [ultimate]`, fingerprint),
		nil,
	)

	gpgWithTag := &v1alpha1.SourceIntegrityGitPolicyGPG{Mode: v1alpha1.SourceIntegrityGitPolicyGPGModeHead, Keys: []string{fingerprint}}
	// And verifying a given revision
	result, legacy, err := verifyGPG(t.Context(), gpgWithTag, gitClient, "1.0")
	require.NoError(t, err)

	assert.True(t, result.IsValid())
	require.NoError(t, result.AsError())
	assert.Equal(t, "Good signature from ignored key D56C4FCA57A46444", legacy)
}

func TestGPGHeadValid(t *testing.T) {
	const sha = "0c7a9c3f939c1f19b518bcdd11e2fce9703c4901"
	const tag = "tag"
	const keyId = "4cfe068f80b1681b"
	testCases := []struct {
		revision string
		check    func(gitClient *gitmocks.Client, logger utilTest.LogHook)
	}{
		{
			revision: sha,
			check: func(gitClient *gitmocks.Client, logger utilTest.LogHook) {
				gitClient.AssertCalled(t, "LsSignatures", mock.Anything, sha, false)
				assert.Empty(t, logger.GetEntries())
			},
		},
		{
			revision: tag,
			check: func(gitClient *gitmocks.Client, logger utilTest.LogHook) {
				gitClient.AssertCalled(t, "LsSignatures", mock.Anything, tag, false)
				assert.Empty(t, logger.GetEntries())
			},
		},
	}

	for _, test := range testCases {
		t.Run("verify "+test.revision, func(t *testing.T) {
			// Given repo with a tagged commit
			gitClient := &gitmocks.Client{}
			gitClient.EXPECT().LsSignatures(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, revision string, _ bool) ([]git.RevisionSignatureInfo, string, error) {
				signatureInfos := []git.RevisionSignatureInfo{{
					Revision: revision, VerificationResult: git.GPGVerificationResultGood, SignatureKeyID: keyId, Date: "ignored", AuthorIdentity: "ignored",
				}}
				legacy := fmt.Sprintf(`gpg: Signature made Wed Feb 26 23:22:34 2020 CET
gpg:                using RSA key %s
gpg: Good signature from "test user <testuser@example.com>" [ultimate]`, keyId)
				return signatureInfos, legacy, nil
			})

			logger := utilTest.LogHook{}
			logrus.AddHook(&logger)
			t.Cleanup(logger.CleanupHook)

			// When using head mode
			gpgWithTag := &v1alpha1.SourceIntegrityGitPolicyGPG{
				Mode: v1alpha1.SourceIntegrityGitPolicyGPGModeHead,
				Keys: []string{keyId, "0000000000000000"},
			}
			// And verifying a given revision
			result, legacy, err := verifyGPG(t.Context(), gpgWithTag, gitClient, test.revision)
			require.NoError(t, err)
			// Then it is checked and valid
			assert.True(t, result.IsValid())
			assert.Equal(t, []string{"GIT/GPG"}, result.PassedChecks())
			test.check(gitClient, logger)
			require.NoError(t, result.AsError())
			assert.Equal(t, "Good signature from ignored key 4cfe068f80b1681b", legacy)
		})
	}
}

// TestGPGSubkeySignature verifies that a commit signed with a signing subkey passes when its
// primary key is the one listed in the policy, and still fails when the primary is not allowed.
func TestGPGSubkeySignature(t *testing.T) {
	const primaryKeyID = "92bfcec2e8161558"
	const subkeyID = "9c698b961c1088db"
	const unrelatedKeyID = "f4b9db205449e1d9"

	// The keyring resolves the signing subkey to its primary key.
	stubPrimaryKeyLookup(t, func(signingKeyID string) (string, error) {
		if signingKeyID == subkeyID {
			return primaryKeyID, nil
		}
		return "", fmt.Errorf("no such key %s", signingKeyID)
	})

	subkeySignature := func() *gitmocks.Client {
		gitClient := &gitmocks.Client{}
		gitClient.EXPECT().LsSignatures(mock.Anything, mock.Anything, mock.Anything).Return(
			[]git.RevisionSignatureInfo{{
				Revision: "1.0", VerificationResult: git.GPGVerificationResultGood, SignatureKeyID: subkeyID, Date: "ignored", AuthorIdentity: "ignored",
			}},
			`gpg: Good signature from "test user <testuser@example.com>" [ultimate]`,
			nil,
		)
		return gitClient
	}

	t.Run("subkey accepted when its primary is allowed", func(t *testing.T) {
		gpg := &v1alpha1.SourceIntegrityGitPolicyGPG{Mode: v1alpha1.SourceIntegrityGitPolicyGPGModeHead, Keys: []string{primaryKeyID}}
		result, _, err := verifyGPG(t.Context(), gpg, subkeySignature(), "1.0")
		require.NoError(t, err)
		assert.True(t, result.IsValid())
		require.NoError(t, result.AsError())
	})

	t.Run("subkey rejected when its primary is not allowed", func(t *testing.T) {
		gpg := &v1alpha1.SourceIntegrityGitPolicyGPG{Mode: v1alpha1.SourceIntegrityGitPolicyGPGModeHead, Keys: []string{unrelatedKeyID}}
		result, _, err := verifyGPG(t.Context(), gpg, subkeySignature(), "1.0")
		require.NoError(t, err)
		assert.False(t, result.IsValid())
		require.ErrorContains(t, result.AsError(), "signed with unallowed key (key_id="+subkeyID+")")
	})
}

// TestVerifyGnuPGSignatureSubkey covers the deprecated legacy verification path: a commit signed
// with a signing subkey is accepted when its primary key is configured, and rejected otherwise.
func TestVerifyGnuPGSignatureSubkey(t *testing.T) {
	const primaryKeyID = "92BFCEC2E8161558"
	const subkeyID = "9C698B961C1088DB"
	const unrelatedKeyID = "F4B9DB205449E1D9"

	stubPrimaryKeyLookup(t, func(signingKeyID string) (string, error) {
		if signingKeyID == subkeyID {
			return primaryKeyID, nil
		}
		return "", fmt.Errorf("no such key %s", signingKeyID)
	})

	verifyResult := `gpg: Signature made Wed Feb 26 23:22:34 2020 CET
gpg:                using RSA key ` + subkeyID + `
gpg: Good signature from "test user <testuser@example.com>" [ultimate]`

	t.Run("subkey accepted when its primary is allowed", func(t *testing.T) {
		assert.Nil(t, VerifyGnuPGSignature("rev", []string{primaryKeyID}, verifyResult))
	})

	t.Run("subkey rejected when its primary is not allowed", func(t *testing.T) {
		cond := VerifyGnuPGSignature("rev", []string{unrelatedKeyID}, verifyResult)
		require.NotNil(t, cond)
		assert.Contains(t, cond.Message, "not allowed in AppProject")
	})
}

func TestDescribeProblems(t *testing.T) {
	const r = "aafc9e88599f24802b113b6278e42eaadda32cd6"
	const a = "Commit Author <nereply@acme.com>"
	const kGood = "AAAAAAAAAAAAAAAA"
	const kOk = "BBBBBBBBBBBBBBB"
	policy := v1alpha1.SourceIntegrityGitPolicyGPG{Keys: []string{kGood, kOk}}

	sig := func(key string, result git.GPGVerificationResult) git.RevisionSignatureInfo {
		return git.RevisionSignatureInfo{
			Revision:           r,
			VerificationResult: result,
			SignatureKeyID:     key,
			AuthorIdentity:     a,
		}
	}

	tests := []struct {
		name     string
		gpg      *v1alpha1.SourceIntegrityGitPolicyGPG
		sigs     []git.RevisionSignatureInfo
		expected []string
		legacy   string
	}{
		{
			name: "report only problems",
			gpg:  &policy,
			sigs: []git.RevisionSignatureInfo{
				sig("bad", git.GPGVerificationResultRevokedKey),
				sig(kGood, git.GPGVerificationResultGood),
				sig("also_bad", git.GPGVerificationResultUntrusted),
			},
			expected: []string{
				"Failed verifying revision " + r + " by '" + a + "': signed with revoked key (key_id=bad)",
				"Failed verifying revision " + r + " by '" + a + "': signed with untrusted key (key_id=also_bad)",
			},
			legacy: "Invalid signature from Commit Author <nereply@acme.com> key bad",
		},
		{
			name: "collapse problems of the same key",
			gpg:  &policy,
			sigs: []git.RevisionSignatureInfo{
				sig("bad", git.GPGVerificationResultRevokedKey),
				sig(kGood, git.GPGVerificationResultGood),
				sig("also_bad", git.GPGVerificationResultUntrusted),
				sig("bad", git.GPGVerificationResultRevokedKey),
			},
			expected: []string{
				"Failed verifying revision " + r + " by '" + a + "': signed with revoked key (key_id=bad)",
				"Failed verifying revision " + r + " by '" + a + "': signed with untrusted key (key_id=also_bad)",
			},
			legacy: "Invalid signature from Commit Author <nereply@acme.com> key bad",
		},
		{
			name: "do not collapse unsigned commits, as they can differ by author",
			gpg:  &policy,
			sigs: []git.RevisionSignatureInfo{
				sig("", git.GPGVerificationResultUnsigned),
				sig("", git.GPGVerificationResultUnsigned),
				sig("", git.GPGVerificationResultUnsigned),
			},
			expected: []string{
				"Failed verifying revision " + r + " by '" + a + "': unsigned (key_id=)",
				"Failed verifying revision " + r + " by '" + a + "': unsigned (key_id=)",
				"Failed verifying revision " + r + " by '" + a + "': unsigned (key_id=)",
			},
			legacy: "Revision is not signed.",
		},
		{
			name: "Report first ten problems only",
			gpg:  &policy,
			sigs: []git.RevisionSignatureInfo{
				sig("revoked", git.GPGVerificationResultRevokedKey),
				sig(kGood, git.GPGVerificationResultGood),
				sig("", git.GPGVerificationResultUnsigned),
				sig("untrusted", git.GPGVerificationResultUntrusted),
				sig("missing", git.GPGVerificationResultMissingKey),
				sig("expired_key", git.GPGVerificationResultExpiredKey),
				sig("expired_sig", git.GPGVerificationResultExpiredSignature),
				sig("bad", git.GPGVerificationResultBad),
				sig("also_bad", git.GPGVerificationResultBad),
				sig("more_bad", git.GPGVerificationResultBad),
				sig("outright_terrible", git.GPGVerificationResultBad),
				// the rest is cut off
				sig("OMG", git.GPGVerificationResultBad),
				sig("nope", git.GPGVerificationResultBad),
				sig("you_gotta_be_kidding_me", git.GPGVerificationResultBad),
			},
			expected: []string{
				"Failed verifying revision " + r + " by '" + a + "': signed with revoked key (key_id=revoked)",
				"Failed verifying revision " + r + " by '" + a + "': unsigned (key_id=)",
				"Failed verifying revision " + r + " by '" + a + "': signed with untrusted key (key_id=untrusted)",
				"Failed verifying revision " + r + " by '" + a + "': signed with key not in keyring (key_id=missing)",
				"Failed verifying revision " + r + " by '" + a + "': signed with expired key (key_id=expired_key)",
				"Failed verifying revision " + r + " by '" + a + "': expired signature (key_id=expired_sig)",
				"Failed verifying revision " + r + " by '" + a + "': bad signature (key_id=bad)",
				"Failed verifying revision " + r + " by '" + a + "': bad signature (key_id=also_bad)",
				"Failed verifying revision " + r + " by '" + a + "': bad signature (key_id=more_bad)",
				"Failed verifying revision " + r + " by '" + a + "': bad signature (key_id=outright_terrible)",
			},
			legacy: "Invalid signature from " + a + " key revoked",
		},
		{
			name: "legacy verification is possitive even when older commits are untrusted, legacy is always shallow",
			gpg:  &policy,
			sigs: []git.RevisionSignatureInfo{
				sig(kGood, git.GPGVerificationResultGood),
				sig("bad", git.GPGVerificationResultBad),
			},
			expected: []string{
				"Failed verifying revision " + r + " by '" + a + "': bad signature (key_id=bad)",
			},
			legacy: "Good signature from " + a + " key AAAAAAAAAAAAAAAA",
		},
		{
			name: "do not collapse commits by key when they differ by the result",
			gpg:  &policy,
			sigs: []git.RevisionSignatureInfo{
				sig(kGood, git.GPGVerificationResultGood),
				sig(kGood, git.GPGVerificationResultBad),
			},
			expected: []string{
				"Failed verifying revision " + r + " by '" + a + "': bad signature (key_id=" + kGood + ")",
			},
			legacy: "Good signature from " + a + " key AAAAAAAAAAAAAAAA",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			problems, legacy := describeProblems(tt.gpg, tt.sigs)
			assert.Equal(t, tt.expected, problems)
			assert.Equal(t, tt.legacy, legacy)
		})
	}
}

func TestGPGStrictValid(t *testing.T) {
	const shaFirst = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const shaSecond = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const shaThird = "cccccccccccccccccccccccccccccccccccccccc"
	const tagFirst = "tag-first"
	const tagSecond = "tag-second"
	const tagThird = "tag-third"

	const keyOfThird = "9c698b961c1088db"
	const keyOfSecond = "f4b9db205449e1d9"
	const keyOfFirst = "92bfcec2e8161558"

	rsi := func(rev string, key string) git.RevisionSignatureInfo {
		return git.RevisionSignatureInfo{
			Revision:           rev,
			VerificationResult: git.GPGVerificationResultGood,
			SignatureKeyID:     key,
			Date:               "ignored",
			AuthorIdentity:     "ignored",
		}
	}
	// To be resolved as lsSignatures[deep][revision]
	lsSignatures := map[bool]map[string][]git.RevisionSignatureInfo{
		// Return info for all preceding revisions. If revision is a tag, start with a tag.
		true: {
			shaFirst:  []git.RevisionSignatureInfo{rsi(shaFirst, keyOfFirst)},
			tagFirst:  []git.RevisionSignatureInfo{rsi(tagFirst, keyOfFirst), rsi(tagFirst, keyOfFirst)},
			shaSecond: []git.RevisionSignatureInfo{rsi(shaSecond, keyOfSecond), rsi(shaFirst, keyOfFirst)},
			tagSecond: []git.RevisionSignatureInfo{rsi(tagSecond, keyOfSecond), rsi(shaSecond, keyOfSecond), rsi(shaFirst, keyOfFirst)},
			shaThird:  []git.RevisionSignatureInfo{rsi(shaThird, keyOfThird), rsi(shaSecond, keyOfSecond), rsi(shaFirst, keyOfFirst)},
			tagThird:  []git.RevisionSignatureInfo{rsi(tagThird, keyOfThird), rsi(shaThird, keyOfThird), rsi(shaSecond, keyOfSecond), rsi(shaFirst, keyOfFirst)},
		},
		// Return info for just the tag or revision
		false: {
			shaFirst:  []git.RevisionSignatureInfo{rsi(shaFirst, keyOfFirst)},
			tagFirst:  []git.RevisionSignatureInfo{rsi(tagFirst, keyOfFirst)},
			shaSecond: []git.RevisionSignatureInfo{rsi(shaSecond, keyOfSecond)},
			tagSecond: []git.RevisionSignatureInfo{rsi(tagSecond, keyOfSecond)},
			shaThird:  []git.RevisionSignatureInfo{rsi(shaThird, keyOfThird)},
			tagThird:  []git.RevisionSignatureInfo{rsi(tagThird, keyOfThird)},
		},
	}

	tests := []struct {
		revision       string
		expectedErr    string
		expectedPassed []string
		expectedLsArgs []any
		expectedLegacy string
	}{
		{
			revision:       shaFirst,
			expectedPassed: []string{"GIT/GPG"},
			expectedLsArgs: []any{shaFirst, true},
			expectedLegacy: "Good signature from ignored key " + keyOfFirst,
		},
		{
			revision:       shaSecond,
			expectedPassed: []string{"GIT/GPG"},
			expectedLsArgs: []any{shaSecond, true},
			expectedLegacy: "Good signature from ignored key " + keyOfSecond,
		},
		{
			revision:       shaThird,
			expectedPassed: []string{},
			expectedErr:    fmt.Sprintf("GIT/GPG: Failed verifying revision %s by 'ignored': signed with unallowed key (key_id=%s)", shaThird, keyOfThird),
			expectedLsArgs: []any{shaThird, true},
			expectedLegacy: "Found good signature made with RSA key " + keyOfThird + ", but this key is not allowed in AppProject",
		},
		{
			revision:       tagFirst,
			expectedPassed: []string{"GIT/GPG"},
			expectedLsArgs: []any{shaFirst, true},
			expectedLegacy: "Good signature from ignored key " + keyOfFirst,
		},
		{
			revision:       tagSecond,
			expectedPassed: []string{"GIT/GPG"},
			expectedLsArgs: []any{shaSecond, true},
			expectedLegacy: "Good signature from ignored key " + keyOfSecond,
		},
		{
			revision:       tagThird,
			expectedPassed: []string{},
			expectedErr: fmt.Sprintf(`GIT/GPG: Failed verifying revision %s by 'ignored': signed with unallowed key (key_id=%s)
GIT/GPG: Failed verifying revision %s by 'ignored': signed with unallowed key (key_id=%s)`, tagThird, keyOfThird, shaThird, keyOfThird),
			expectedLsArgs: []any{shaThird, true},
			expectedLegacy: "Found good signature made with RSA key " + keyOfThird + ", but this key is not allowed in AppProject",
		},
	}

	for _, test := range tests {
		t.Run("verify "+test.revision, func(t *testing.T) {
			// The fabricated keys are not in any keyring, so deterministically fail subkey resolution.
			stubPrimaryKeyLookup(t, func(signingKeyID string) (string, error) {
				return "", fmt.Errorf("no such key %s", signingKeyID)
			})

			// Given repo with a tagged commit
			gitClient := &gitmocks.Client{}
			gitClient.EXPECT().LsSignatures(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
				func(_ context.Context, revision string, deep bool) (info []git.RevisionSignatureInfo, legacy string, err error) {
					if ret, ok := lsSignatures[deep][revision]; ok {
						legacy := fmt.Sprintf(`gpg: Signature made %s
gpg:                using RSA key D6E87BF6B9AE64079FFEDC02%s
gpg: Good signature from "%s" [ultimate]`, "Wed Feb 26 23:22:34 2020 CET", ret[0].SignatureKeyID, ret[0].AuthorIdentity)
						return ret, legacy, nil
					}

					panic("unknown revision " + revision)
				},
			)

			logger := utilTest.LogHook{}
			logrus.AddHook(&logger)
			t.Cleanup(logger.CleanupHook)

			// When using strict mode
			gpgWithTag := &v1alpha1.SourceIntegrityGitPolicyGPG{
				Mode: v1alpha1.SourceIntegrityGitPolicyGPGModeStrict,
				Keys: []string{keyOfFirst, keyOfSecond},
			}
			// And verifying a given revision
			result, legacy, err := verifyGPG(t.Context(), gpgWithTag, gitClient, test.revision)
			require.NoError(t, err)

			// Then it is checked and valid
			err = result.AsError()
			if test.expectedErr == "" {
				require.NoError(t, err)
				assert.True(t, result.IsValid())
			} else {
				require.Error(t, err)
				assert.Equal(t, test.expectedErr, err.Error())
				assert.False(t, result.IsValid())
			}
			assert.Equal(t, test.expectedLegacy, legacy)
			assert.Equal(t, test.expectedPassed, result.PassedChecks())
			assert.Empty(t, logger.GetEntries())
		})
	}
}

func TestSignedRevisionOnly(t *testing.T) {
	const repoURL = "https://github.com/group/app.git"
	const keyID = "4cfe068f80b1681b"
	const sha = "0c7a9c3f939c1f19b518bcdd11e2fce9703c4901"

	si := func(signedTagsOnly bool) *v1alpha1.SourceIntegrity {
		return &v1alpha1.SourceIntegrity{Git: &v1alpha1.SourceIntegrityGit{
			Policies: []*v1alpha1.SourceIntegrityGitPolicy{{
				Repos:              []v1alpha1.SourceIntegrityGitPolicyRepo{{URL: "https://github.com/group/*"}},
				SignedRevisionOnly: signedTagsOnly,
				GPG: &v1alpha1.SourceIntegrityGitPolicyGPG{
					Mode: v1alpha1.SourceIntegrityGitPolicyGPGModeHead,
					Keys: []string{keyID},
				},
			}},
		}}
	}

	// Make the inner GPG check succeed
	goodSignature := func(gitClient *gitmocks.Client) {
		gitClient.EXPECT().LsSignatures(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
			func(_ context.Context, revision string, _ bool) ([]git.RevisionSignatureInfo, string, error) {
				return []git.RevisionSignatureInfo{{
					Revision: revision, VerificationResult: git.GPGVerificationResultGood,
					SignatureKeyID: keyID, Date: "ignored", AuthorIdentity: "ignored",
				}}, `gpg: Good signature from "test user <testuser@example.com>" [ultimate]`, nil
			})
	}

	// `git cat-file -t` reports revType
	// `git rev-parse --symbolic-full-name` reports refName
	testCases := []struct {
		name            string
		signedTagsOnly  bool
		revision        string
		revType         string
		revTypeErr      error
		refName         string
		expectedProblem string
		loggerOutput    []string
	}{
		{
			name:           "annotated tag passes the gate",
			signedTagsOnly: true,
			revision:       "v1.0",
			revType:        "tag",
		},
		{
			name:           "commit sha passes the gate",
			signedTagsOnly: true,
			revision:       sha,
			revType:        "commit",
		},
		{
			name:            "lightweight tag is rejected before verification",
			signedTagsOnly:  true,
			revision:        "v1.0-lightweight",
			revType:         "commit",
			refName:         "refs/tags/v1.0-lightweight",
			expectedProblem: "SignedRevisionOnly is enabled, v1.0-lightweight resolves to refs/tags/v1.0-lightweight. Only commit SHAs and annotated tags can be verified",
		},
		{
			name:            "branch is rejected before verification",
			signedTagsOnly:  true,
			revision:        "main",
			revType:         "commit",
			refName:         "refs/heads/main",
			expectedProblem: "SignedRevisionOnly is enabled, main resolves to refs/heads/main. Only commit SHAs and annotated tags can be verified",
		},
		{
			name:            "remote tracking branch is rejected before verification",
			signedTagsOnly:  true,
			revision:        "origin/main",
			revType:         "commit",
			refName:         "refs/remotes/origin/main",
			expectedProblem: "SignedRevisionOnly is enabled, origin/main resolves to refs/remotes/origin/main. Only commit SHAs and annotated tags can be verified",
		},
		{
			name:            "HEAD is rejected before verification",
			signedTagsOnly:  true,
			revision:        "HEAD",
			revType:         "commit",
			refName:         "refs/heads/main",
			expectedProblem: "SignedRevisionOnly is enabled, HEAD resolves to refs/heads/main. Only commit SHAs and annotated tags can be verified",
		},
		{
			name:            "revision that does not exist is rejected before verification",
			signedTagsOnly:  true,
			revision:        "v9.9",
			revTypeErr:      errors.New("fatal: Not a valid object name v9.9"),
			expectedProblem: "SignedRevisionOnly is enabled, cannot verify revision v9.9",
			loggerOutput:    []string{"fatal: Not a valid object name v9.9"},
		},
		{
			name:            "revision that is not a commit is rejected before verification",
			signedTagsOnly:  true,
			revision:        sha,
			revType:         "blob",
			expectedProblem: "SignedRevisionOnly is enabled, revision " + sha + " is a git blob, not a commit or an annotated tag",
		},
		{
			name:           "gate is not applied when SignedRevisionOnly is off",
			signedTagsOnly: false,
			revision:       "main",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			gitClient := &gitmocks.Client{}
			gitClient.EXPECT().RepoURL().Return(repoURL)

			if tc.signedTagsOnly {
				gitClient.EXPECT().GetRevisionType(mock.Anything, tc.revision).Return(tc.revType, tc.revTypeErr)
				// Only reached for a revision that resolves to a commit.
				if tc.revTypeErr == nil && tc.revType == "commit" {
					gitClient.EXPECT().GetSymbolicFullName(mock.Anything, tc.revision).Return(tc.refName, nil)
				}
			}
			if tc.expectedProblem == "" {
				goodSignature(gitClient)
			}

			logger := utilTest.LogHook{}
			logrus.AddHook(&logger)
			t.Cleanup(logger.CleanupHook)

			result, legacy, err := VerifyGit(t.Context(), si(tc.signedTagsOnly), gitClient, tc.revision)
			require.NoError(t, err)
			require.NotNil(t, result)

			if tc.expectedProblem != "" {
				assert.False(t, result.IsValid())
				require.EqualError(t, result.AsError(), "GIT: "+tc.expectedProblem)
				assert.Empty(t, result.PassedChecks())
				assert.Equal(t, tc.expectedProblem, legacy)
				gitClient.AssertNotCalled(t, "LsSignatures", mock.Anything, mock.Anything, mock.Anything)
				if len(tc.loggerOutput) == 0 {
					assert.Empty(t, logger.GetEntries())
				} else {
					assert.Equal(t, tc.loggerOutput, logger.GetEntries())
				}
				return
			}

			assert.True(t, result.IsValid())
			assert.Equal(t, []string{"GIT/GPG"}, result.PassedChecks())

			gitClient.AssertCalled(t, "LsSignatures", mock.Anything, tc.revision, false)
			if !tc.signedTagsOnly {
				gitClient.AssertNotCalled(t, "GetRevisionType", mock.Anything, mock.Anything)
				gitClient.AssertNotCalled(t, "GetSymbolicFullName", mock.Anything, mock.Anything)
			}
			if len(tc.loggerOutput) == 0 {
				assert.Empty(t, logger.GetEntries())
			} else {
				assert.Equal(t, tc.loggerOutput, logger.GetEntries())
			}
		})
	}
}

func TestSignedRevisionOnlyGitFailure(t *testing.T) {
	const repoURL = "https://github.com/group/app.git"

	si := &v1alpha1.SourceIntegrity{Git: &v1alpha1.SourceIntegrityGit{
		Policies: []*v1alpha1.SourceIntegrityGitPolicy{{
			Repos:              []v1alpha1.SourceIntegrityGitPolicyRepo{{URL: "https://github.com/group/*"}},
			SignedRevisionOnly: true,
			GPG: &v1alpha1.SourceIntegrityGitPolicyGPG{
				Mode: v1alpha1.SourceIntegrityGitPolicyGPGModeHead,
				Keys: []string{"4cfe068f80b1681b"},
			},
		}},
	}}

	gitClient := &gitmocks.Client{}
	gitClient.EXPECT().RepoURL().Return(repoURL)
	gitClient.EXPECT().GetRevisionType(mock.Anything, "v1.0").Return("commit", nil)
	gitClient.EXPECT().GetSymbolicFullName(mock.Anything, "v1.0").Return("", errors.New("fatal: not a git repository"))

	result, legacy, err := VerifyGit(t.Context(), si, gitClient, "v1.0")
	require.ErrorContains(t, err, "fatal: not a git repository")
	assert.Nil(t, result)
	assert.Empty(t, legacy)
	gitClient.AssertNotCalled(t, "LsSignatures", mock.Anything, mock.Anything, mock.Anything)
}

func TestSignedRevisionOnlyWithoutGPGCheck(t *testing.T) {
	const repoURL = "https://github.com/group/app.git"
	const keyID = "4cfe068f80b1681b"

	si := func(gpg *v1alpha1.SourceIntegrityGitPolicyGPG) *v1alpha1.SourceIntegrity {
		return &v1alpha1.SourceIntegrity{Git: &v1alpha1.SourceIntegrityGit{
			Policies: []*v1alpha1.SourceIntegrityGitPolicy{{
				Repos:              []v1alpha1.SourceIntegrityGitPolicyRepo{{URL: "https://github.com/group/*"}},
				SignedRevisionOnly: true,
				GPG:                gpg,
			}},
		}}
	}

	testCases := []struct {
		name         string
		gpg          *v1alpha1.SourceIntegrityGitPolicyGPG
		gpgDisabled  bool
		expectedLogs []string
	}{
		{
			name:         "no GPG criteria declared",
			expectedLogs: []string{},
		},
		{
			name:         "GPG mode none",
			gpg:          &v1alpha1.SourceIntegrityGitPolicyGPG{Mode: v1alpha1.SourceIntegrityGitPolicyGPGModeNone},
			expectedLogs: []string{},
		},
		{
			name:         "GPG turned off by ARGOCD_GPG_ENABLED",
			gpg:          &v1alpha1.SourceIntegrityGitPolicyGPG{Mode: v1alpha1.SourceIntegrityGitPolicyGPGModeHead, Keys: []string{keyID}},
			gpgDisabled:  true,
			expectedLogs: []string{"SourceIntegrity criteria for git+gpg declared, but it is turned off by ARGOCD_GPG_ENABLED"},
		},
		{
			name:         "GPG mode none while turned off by ARGOCD_GPG_ENABLED",
			gpg:          &v1alpha1.SourceIntegrityGitPolicyGPG{Mode: v1alpha1.SourceIntegrityGitPolicyGPGModeNone},
			gpgDisabled:  true,
			expectedLogs: []string{},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.gpgDisabled {
				t.Setenv("ARGOCD_GPG_ENABLED", "false")
				resetGPGDisabledWarning(t)
			}

			logger := utilTest.LogHook{}
			logrus.AddHook(&logger)
			t.Cleanup(logger.CleanupHook)

			for _, revision := range []string{"v1.0", "main"} {
				gitClient := &gitmocks.Client{}
				gitClient.EXPECT().RepoURL().Return(repoURL)

				result, legacy, err := VerifyGit(t.Context(), si(tc.gpg), gitClient, revision)
				require.EqualError(t, err, "SignedRevisionOnly is enabled without verification for SourceIntegrity policy for [{URL:https://github.com/group/*}]", "revision %s", revision)
				assert.Nil(t, result)
				assert.Empty(t, legacy)
				gitClient.AssertNotCalled(t, "GetRevisionType", mock.Anything, mock.Anything)
				gitClient.AssertNotCalled(t, "LsSignatures", mock.Anything, mock.Anything, mock.Anything)
			}

			// SignedRevisionOnly is a criteria, so the policy is not skipped over as having nothing to check
			assert.True(t, HasCriteria(si(tc.gpg), v1alpha1.ApplicationSource{RepoURL: repoURL}))

			assert.Equal(t, tc.expectedLogs, logger.GetEntries())
		})
	}
}

func TestGPGStrictShallowRepoFails(t *testing.T) {
	const revision = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	gitClient := &gitmocks.Client{}
	gitClient.EXPECT().LsSignatures(mock.Anything, revision, true).Return(nil, "", errors.New("shallow repository lacks history required for deep signature verification, use full clone"))

	policy := &v1alpha1.SourceIntegrityGitPolicyGPG{
		Mode: v1alpha1.SourceIntegrityGitPolicyGPGModeStrict,
		Keys: []string{"1234ABCD1234ABCD"},
	}

	_, _, err := verifyGPG(t.Context(), policy, gitClient, revision)
	require.Error(t, err)
	require.ErrorContains(t, err, "shallow repository lacks history required for deep signature verification, use full clone")
}
