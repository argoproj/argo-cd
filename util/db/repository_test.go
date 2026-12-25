package db

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/argoproj/argo-cd/v3/common"
	appsv1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/util/settings"
)

var repoArgoCD = &corev1.Secret{
	Namespace: testNamespace,
	Name:      "some-repo-secret",
	Annotations: map[string]string{
		common.AnnotationKeyManagedBy: common.AnnotationValueManagedByArgoCD,
	},
	Labels: map[string]string{
		common.LabelKeySecretType: common.LabelValueSecretTypeRepository,
	},
	Data: map[string][]byte{
		"name":     []byte("SomeRepo"),
		"url":      []byte("git@github.com:argoproj/argo-cd.git"),
		"username": []byte("someUsername"),
		"password": []byte("somePassword"),
		"type":     []byte("git"),
	},
}

var repoArgoProj = &corev1.Secret{
	Namespace: testNamespace,
	Name:      "some-other-repo-secret",
	Annotations: map[string]string{
		common.AnnotationKeyManagedBy: common.AnnotationValueManagedByArgoCD,
	},
	Labels: map[string]string{
		common.LabelKeySecretType: common.LabelValueSecretTypeRepository,
	},
	Data: map[string][]byte{
		"name":     []byte("OtherRepo"),
		"url":      []byte("git@github.com:argoproj/argoproj.git"),
		"username": []byte("someUsername"),
		"password": []byte("somePassword"),
		"type":     []byte("git"),
	},
}

var repoArgoCDWrite = &corev1.Secret{
	Namespace: testNamespace,
	Name:      "some-repo-secret",
	Annotations: map[string]string{
		common.AnnotationKeyManagedBy: common.AnnotationValueManagedByArgoCD,
	},
	Labels: map[string]string{
		common.LabelKeySecretType: common.LabelValueSecretTypeRepositoryWrite,
	},
	Data: map[string][]byte{
		"name":     []byte("SomeRepo"),
		"url":      []byte("git@github.com:argoproj/argo-cd.git"),
		"username": []byte("someUsername"),
		"password": []byte("somePassword"),
		"type":     []byte("git"),
	},
}

var repoArgoProjWrite = &corev1.Secret{
	Namespace: testNamespace,
	Name:      "some-other-repo-secret",
	Annotations: map[string]string{
		common.AnnotationKeyManagedBy: common.AnnotationValueManagedByArgoCD,
	},
	Labels: map[string]string{
		common.LabelKeySecretType: common.LabelValueSecretTypeRepositoryWrite,
	},
	Data: map[string][]byte{
		"name":     []byte("OtherRepo"),
		"url":      []byte("git@github.com:argoproj/argoproj.git"),
		"username": []byte("someUsername"),
		"password": []byte("somePassword"),
		"type":     []byte("git"),
	},
}

func TestDb_CreateRepository(t *testing.T) {
	t.Parallel()
	clientset := getClientset()
	settingsManager := settings.NewSettingsManager(t.Context(), clientset, testNamespace)
	testee := &db{
		ns:            testNamespace,
		kubeclientset: clientset,
		settingsMgr:   settingsManager,
	}

	input := &appsv1.Repository{
		Name:     "TestRepo",
		Repo:     "git@github.com:argoproj/argo-cd.git",
		Username: "someUsername",
		Password: "somePassword",
	}

	// The repository was indeed created successfully
	output, err := testee.CreateRepository(t.Context(), input)
	require.NoError(t, err)
	assert.Same(t, input, output)

	secret, err := clientset.CoreV1().Secrets(testNamespace).Get(
		t.Context(),
		RepoURLToSecretName(repoSecretPrefix, input.Repo, ""),
		metav1.GetOptions{},
	)
	assert.NotNil(t, secret)
	require.NoError(t, err)
}

func TestDb_GetRepository(t *testing.T) {
	t.Parallel()
	clientset := getClientset(repoArgoCD, repoArgoProj)
	settingsManager := settings.NewSettingsManager(t.Context(), clientset, testNamespace)
	testee := &db{
		ns:            testNamespace,
		kubeclientset: clientset,
		settingsMgr:   settingsManager,
	}

	repository, err := testee.GetRepository(t.Context(), "git@github.com:argoproj/argoproj.git", "")
	require.NoError(t, err)
	require.NotNil(t, repository)
	assert.Equal(t, "OtherRepo", repository.Name)

	repository, err = testee.GetRepository(t.Context(), "git@github.com:argoproj/argo-cd.git", "")
	require.NoError(t, err)
	require.NotNil(t, repository)
	assert.Equal(t, "SomeRepo", repository.Name)

	repository, err = testee.GetRepository(t.Context(), "git@github.com:argoproj/not-existing.git", "")
	require.NoError(t, err)
	assert.NotNil(t, repository)
	assert.Equal(t, "git@github.com:argoproj/not-existing.git", repository.Repo)
}

func TestDb_GetWriteRepository(t *testing.T) {
	t.Parallel()
	clientset := getClientset(repoArgoCDWrite, repoArgoProjWrite)
	settingsManager := settings.NewSettingsManager(t.Context(), clientset, testNamespace)
	testee := &db{
		ns:            testNamespace,
		kubeclientset: clientset,
		settingsMgr:   settingsManager,
	}

	repository, err := testee.GetWriteRepository(t.Context(), "git@github.com:argoproj/argoproj.git", "")
	require.NoError(t, err)
	require.NotNil(t, repository)
	assert.Equal(t, "OtherRepo", repository.Name)

	repository, err = testee.GetWriteRepository(t.Context(), "git@github.com:argoproj/argo-cd.git", "")
	require.NoError(t, err)
	require.NotNil(t, repository)
	assert.Equal(t, "SomeRepo", repository.Name)
}

func TestDb_GetWriteRepository_SecretNotFound_DefaultRepo(t *testing.T) {
	t.Parallel()
	clientset := getClientset(repoArgoCD)
	settingsManager := settings.NewSettingsManager(t.Context(), clientset, testNamespace)
	testee := &db{
		ns:            testNamespace,
		kubeclientset: clientset,
		settingsMgr:   settingsManager,
	}

	repository, err := testee.GetWriteRepository(t.Context(), "git@github.com:argoproj/argo-cd.git", "")
	require.NoError(t, err)
	require.NotNil(t, repository)
	assert.Empty(t, repository.Name)
}

func TestDb_ListRepositories(t *testing.T) {
	t.Parallel()
	clientset := getClientset(repoArgoCD, repoArgoProj)
	settingsManager := settings.NewSettingsManager(t.Context(), clientset, testNamespace)
	testee := &db{
		ns:            testNamespace,
		kubeclientset: clientset,
		settingsMgr:   settingsManager,
	}

	repositories, err := testee.ListRepositories(t.Context())
	require.NoError(t, err)
	assert.Len(t, repositories, 2)
}

func TestDb_UpdateRepository(t *testing.T) {
	t.Parallel()
	secretRepository := &appsv1.Repository{
		Name:     "SomeRepo",
		Repo:     "git@github.com:argoproj/argo-cd.git",
		Username: "someUsername",
		Password: "somePassword",
		Type:     "git",
	}

	clientset := getClientset(repoArgoCD)
	settingsManager := settings.NewSettingsManager(t.Context(), clientset, testNamespace)
	testee := &db{
		ns:            testNamespace,
		kubeclientset: clientset,
		settingsMgr:   settingsManager,
	}

	secretRepository.Username = "UpdatedUsername"
	repository, err := testee.UpdateRepository(t.Context(), secretRepository)
	require.NoError(t, err)
	assert.NotNil(t, repository)
	assert.Same(t, secretRepository, repository)

	secret, err := clientset.CoreV1().Secrets(testNamespace).Get(
		t.Context(),
		"some-repo-secret",
		metav1.GetOptions{},
	)
	require.NoError(t, err)
	assert.NotNil(t, secret)
	assert.Equal(t, "UpdatedUsername", string(secret.Data["username"]))
}

func TestDb_DeleteRepository(t *testing.T) {
	t.Parallel()
	clientset := getClientset(repoArgoCD, repoArgoProj)
	settingsManager := settings.NewSettingsManager(t.Context(), clientset, testNamespace)
	testee := &db{
		ns:            testNamespace,
		kubeclientset: clientset,
		settingsMgr:   settingsManager,
	}

	err := testee.DeleteRepository(t.Context(), "git@github.com:argoproj/argoproj.git", "")
	require.NoError(t, err)

	err = testee.DeleteRepository(t.Context(), "git@github.com:argoproj/argo-cd.git", "")
	require.NoError(t, err)

	_, err = clientset.CoreV1().Secrets(testNamespace).Get(t.Context(), "some-repo-secret", metav1.GetOptions{})
	require.Error(t, err)
}

func TestDb_GetRepositoryCredentials(t *testing.T) {
	t.Parallel()
	gitHubRepoCredsSecret := &corev1.Secret{
		Namespace: testNamespace,
		Name:      "some-repocreds-secret",
		Labels: map[string]string{
			common.LabelKeySecretType: common.LabelValueSecretTypeRepoCreds,
		},
		Data: map[string][]byte{
			"type":     []byte("git"),
			"url":      []byte("git@github.com:argoproj"),
			"username": []byte("someUsername"),
			"password": []byte("somePassword"),
		},
	}
	gitLabRepoCredsSecret := &corev1.Secret{
		Namespace: testNamespace,
		Name:      "some-other-repocreds-secret",
		Labels: map[string]string{
			common.LabelKeySecretType: common.LabelValueSecretTypeRepoCreds,
		},
		Data: map[string][]byte{
			"type":     []byte("git"),
			"url":      []byte("git@gitlab.com"),
			"username": []byte("someUsername"),
			"password": []byte("somePassword"),
		},
	}

	clientset := getClientset(gitHubRepoCredsSecret, gitLabRepoCredsSecret)
	testee := NewDB(testNamespace, settings.NewSettingsManager(t.Context(), clientset, testNamespace), clientset)

	repoCreds, err := testee.GetRepositoryCredentials(t.Context(), "git@github.com:argoproj/argoproj.git")
	require.NoError(t, err)
	require.NotNil(t, repoCreds)
	assert.Equal(t, "git@github.com:argoproj", repoCreds.URL)

	repoCreds, err = testee.GetRepositoryCredentials(t.Context(), "git@gitlab.com:someorg/foobar.git")
	require.NoError(t, err)
	require.NotNil(t, repoCreds)
	assert.Equal(t, "git@gitlab.com", repoCreds.URL)

	repoCreds, err = testee.GetRepositoryCredentials(t.Context(), "git@github.com:example/not-existing.git")
	require.NoError(t, err)
	assert.Nil(t, repoCreds)
}

func TestRepoURLToSecretName(t *testing.T) {
	t.Parallel()
	tables := []struct {
		repoURL    string
		secretName string
		project    string
	}{{
		repoURL:    "git://git@github.com:argoproj/ARGO-cd.git",
		secretName: "repo-83273445",
		project:    "",
	}, {
		repoURL:    "git://git@github.com:argoproj/ARGO-cd.git",
		secretName: "repo-2733415816",
		project:    "foobar",
	}, {
		repoURL:    "https://github.com/argoproj/ARGO-cd",
		secretName: "repo-1890113693",
		project:    "",
	}, {
		repoURL:    "https://github.com/argoproj/ARGO-cd",
		secretName: "repo-4161185408",
		project:    "foobar",
	}, {
		repoURL:    "https://github.com/argoproj/argo-cd",
		secretName: "repo-42374749",
		project:    "",
	}, {
		repoURL:    "https://github.com/argoproj/argo-cd",
		secretName: "repo-1894545728",
		project:    "foobar",
	}, {
		repoURL:    "https://github.com/argoproj/argo-cd.git",
		secretName: "repo-821842295",
		project:    "",
	}, {
		repoURL:    "https://github.com/argoproj/argo-cd.git",
		secretName: "repo-1474166686",
		project:    "foobar",
	}, {
		repoURL:    "https://github.com/argoproj/argo_cd.git",
		secretName: "repo-1049844989",
		project:    "",
	}, {
		repoURL:    "https://github.com/argoproj/argo_cd.git",
		secretName: "repo-3916272608",
		project:    "foobar",
	}, {
		repoURL:    "ssh://git@github.com/argoproj/argo-cd.git",
		secretName: "repo-3569564120",
		project:    "",
	}, {
		repoURL:    "ssh://git@github.com/argoproj/argo-cd.git",
		secretName: "repo-754834421",
		project:    "foobar",
	}}

	for _, v := range tables {
		sn := RepoURLToSecretName(repoSecretPrefix, v.repoURL, v.project)
		assert.Equal(t, sn, v.secretName, "Expected secret name %q for repo %q; instead, got %q", v.secretName, v.repoURL, sn)
	}
}

func Test_CredsURLToSecretName(t *testing.T) {
	tables := map[string]string{
		"git://git@github.com:argoproj":  "creds-2483499391",
		"git://git@github.com:argoproj/": "creds-1465032944",
		"git@github.com:argoproj":        "creds-2666065091",
		"git@github.com:argoproj/":       "creds-346879876",
	}

	for k, v := range tables {
		sn := RepoURLToSecretName(credSecretPrefix, k, "")
		assert.Equal(t, sn, v, "Expected secret name %q for repo %q; instead, got %q", v, k, sn)
	}
}

func Test_GetProjectRepositories(t *testing.T) {
	repoSecretWithProject := &corev1.Secret{
		Namespace: testNamespace,
		Name:      "some-repo-secret",
		Labels: map[string]string{
			common.LabelKeySecretType: common.LabelValueSecretTypeRepository,
		},
		Data: map[string][]byte{
			"type":    []byte("git"),
			"url":     []byte("git@github.com:argoproj/argo-cd"),
			"project": []byte("some-project"),
		},
	}

	repoSecretWithoutProject := &corev1.Secret{
		Namespace: testNamespace,
		Name:      "some-other-repo-secret",
		Labels: map[string]string{
			common.LabelKeySecretType: common.LabelValueSecretTypeRepository,
		},
		Data: map[string][]byte{
			"type": []byte("git"),
			"url":  []byte("git@github.com:argoproj/argo-cd"),
		},
	}

	clientset := getClientset(repoSecretWithProject, repoSecretWithoutProject)
	argoDB := NewDB(testNamespace, settings.NewSettingsManager(t.Context(), clientset, testNamespace), clientset)

	repos, err := argoDB.GetProjectRepositories("some-project")
	require.NoError(t, err)
	assert.Len(t, repos, 1)
	assert.Equal(t, "git@github.com:argoproj/argo-cd", repos[0].Repo)
}

func TestDb_ListHelmRepositories_EnrichCreds(t *testing.T) {
	t.Parallel()
	repoSecret := func(name, url, user, pass string) *corev1.Secret {
		return &corev1.Secret{
			Name:      name,
			Namespace: testNamespace,
			Labels:    map[string]string{common.LabelKeySecretType: common.LabelValueSecretTypeRepository},
			Data:      map[string][]byte{"type": []byte("helm"), "name": []byte(name), "url": []byte(url), "username": []byte(user), "password": []byte(pass)},
		}
	}
	credsSecret := func(name, url, user, pass string) *corev1.Secret {
		return &corev1.Secret{
			Name:      name,
			Namespace: testNamespace,
			Labels:    map[string]string{common.LabelKeySecretType: common.LabelValueSecretTypeRepoCreds},
			Data:      map[string][]byte{"url": []byte(url), "username": []byte(user), "password": []byte(pass)},
		}
	}

	clientset := getClientset(
		repoSecret("alpha", "https://charts.example.com/team/alpha", "", ""),
		repoSecret("beta", "https://charts.example.com/team/beta", "", ""),
		repoSecret("payments", "https://charts.example.com/team/payments", "", ""),
		repoSecret("inline", "https://charts.example.com/team/inline", "inline-u", "inline-p"),
		repoSecret("public", "https://public.example.com/charts", "", ""),
		credsSecret("creds-short", "https://charts.example.com/team", "team-u", "team-p"),
		credsSecret("creds-long", "https://charts.example.com/team/payments.git", "pay-u", "pay-p"),
	)
	argoDB := NewDB(testNamespace, settings.NewSettingsManager(t.Context(), clientset, testNamespace), clientset)

	repos, err := argoDB.ListHelmRepositories(t.Context())
	require.NoError(t, err)
	require.Len(t, repos, 5)

	byName := make(map[string]*appsv1.Repository, len(repos))
	for _, r := range repos {
		byName[r.Name] = r
	}
	assert.Equal(t, "team-u", byName["alpha"].Username)
	assert.True(t, byName["alpha"].InheritedCreds)
	assert.Equal(t, "team-u", byName["beta"].Username)
	assert.True(t, byName["beta"].InheritedCreds)
	assert.Equal(t, "pay-u", byName["payments"].Username)
	assert.True(t, byName["payments"].InheritedCreds)
	assert.Equal(t, "inline-u", byName["inline"].Username)
	assert.False(t, byName["inline"].InheritedCreds)
	assert.Empty(t, byName["public"].Username)
	assert.False(t, byName["public"].InheritedCreds)
}

func BenchmarkListHelmRepositories(b *testing.B) {
	for _, tc := range []struct {
		n, m  int
		match bool
	}{{10, 50, false}, {100, 5, false}, {100, 50, false}, {100, 50, true}, {200, 50, false}} {
		name := "repos=" + strconv.Itoa(tc.n) + "/templates=" + strconv.Itoa(tc.m) + "/match=" + strconv.FormatBool(tc.match)
		b.Run(name, func(b *testing.B) {
			objs := make([]runtime.Object, 0, tc.n+tc.m)
			for i := range tc.n {
				s := strconv.Itoa(i)
				objs = append(objs, &corev1.Secret{
					Name:      "repo-" + s,
					Namespace: testNamespace,
					Labels:    map[string]string{common.LabelKeySecretType: common.LabelValueSecretTypeRepository},
					Data:      map[string][]byte{"type": []byte("helm"), "name": []byte("repo-" + s), "url": []byte("https://charts.example.com/team/repo-" + s)},
				})
			}
			for j := range tc.m {
				s := strconv.Itoa(j)
				credURL := "https://git.example.com/group-" + s
				if tc.match && j == tc.m-1 {
					credURL = "https://charts.example.com/team"
				}
				objs = append(objs, &corev1.Secret{
					Name:      "creds-" + s,
					Namespace: testNamespace,
					Labels:    map[string]string{common.LabelKeySecretType: common.LabelValueSecretTypeRepoCreds},
					Data:      map[string][]byte{"url": []byte(credURL), "username": []byte("u"), "password": []byte("p")},
				})
			}
			clientset := getClientset(objs...)
			argoDB := NewDB(testNamespace, settings.NewSettingsManager(b.Context(), clientset, testNamespace), clientset)
			if _, err := argoDB.ListHelmRepositories(b.Context()); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				if _, err := argoDB.ListHelmRepositories(b.Context()); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
