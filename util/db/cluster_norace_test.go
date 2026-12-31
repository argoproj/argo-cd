//go:build !race

package db

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/argoproj/argo-cd/v3/common"

	"github.com/stretchr/testify/assert"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	testutil "github.com/argoproj/argo-cd/v3/test"
	"github.com/argoproj/argo-cd/v3/util/settings"
)

func TestWatchClusters_CreateRemoveCluster(t *testing.T) {
	// !race:
	// Intermittent failure when running TestWatchClusters_LocalClusterModifications with -race, likely due to race condition
	// https://github.com/argoproj/argo-cd/issues/4755
	emptyArgoCDConfigMap := &corev1.ConfigMap{
		Name:      common.ArgoCDConfigMapName,
		Namespace: fakeNamespace,
		Labels: map[string]string{
			"app.kubernetes.io/part-of": "argocd",
		},
		Data: map[string]string{},
	}
	argoCDSecret := &corev1.Secret{
		Name:      common.ArgoCDSecretName,
		Namespace: fakeNamespace,
		Labels: map[string]string{
			"app.kubernetes.io/part-of": "argocd",
		},
		Data: map[string][]byte{
			"admin.password":   nil,
			"server.secretkey": nil,
		},
	}
	kubeclientset := fake.NewClientset(emptyArgoCDConfigMap, argoCDSecret)
	settingsManager := settings.NewSettingsManager(t.Context(), kubeclientset, fakeNamespace)
	watchClientSet := newWatchNotifyingClientSet(kubeclientset)
	db := NewDB(fakeNamespace, settingsManager, watchClientSet)
	completed := runWatchTest(t, watchClientSet, db, []func(old *v1alpha1.Cluster, new *v1alpha1.Cluster){
		func(old *v1alpha1.Cluster, new *v1alpha1.Cluster) {
			assert.Nil(t, old)
			assert.Equal(t, v1alpha1.KubernetesInternalAPIServerAddr, new.Server)

			_, err := db.CreateCluster(t.Context(), &v1alpha1.Cluster{
				Server: "https://minikube",
				Name:   "minikube",
			})
			assert.NoError(t, err)
		},
		func(old *v1alpha1.Cluster, new *v1alpha1.Cluster) {
			assert.Nil(t, old)
			assert.Equal(t, "https://minikube", new.Server)
			assert.Equal(t, "minikube", new.Name)

			assert.NoError(t, db.DeleteCluster(t.Context(), "https://minikube"))
		},
		func(old *v1alpha1.Cluster, new *v1alpha1.Cluster) {
			assert.Nil(t, new)
			assert.Equal(t, "https://minikube", old.Server)
		},
	})
	assert.True(t, completed, "Failed due to timeout")
}

func TestWatchClusters_DeleteClusterWithTrailingSlash(t *testing.T) {
	// !race:
	// Intermittent failure when running with -race, likely due to race condition
	// https://github.com/argoproj/argo-cd/issues/4755
	emptyArgoCDConfigMap := &corev1.ConfigMap{
		Name:      common.ArgoCDConfigMapName,
		Namespace: fakeNamespace,
		Labels: map[string]string{
			"app.kubernetes.io/part-of": "argocd",
		},
		Data: map[string]string{},
	}
	argoCDSecret := &corev1.Secret{
		Name:      common.ArgoCDSecretName,
		Namespace: fakeNamespace,
		Labels: map[string]string{
			"app.kubernetes.io/part-of": "argocd",
		},
		Data: map[string][]byte{
			"admin.password":   nil,
			"server.secretkey": nil,
		},
	}
	kubeclientset := fake.NewClientset(emptyArgoCDConfigMap, argoCDSecret)
	settingsManager := settings.NewSettingsManager(t.Context(), kubeclientset, fakeNamespace)
	watchClientSet := newWatchNotifyingClientSet(kubeclientset)
	db := NewDB(fakeNamespace, settingsManager, watchClientSet)
	// A cluster secret created declaratively can have a server with a trailing slash.
	clusterSecret := &corev1.Secret{
		Name:      "mycluster",
		Namespace: fakeNamespace,
		Labels: map[string]string{
			common.LabelKeySecretType: common.LabelValueSecretTypeCluster,
		},
		Data: map[string][]byte{
			"name":   []byte("minikube"),
			"server": []byte("https://minikube/"),
			"config": []byte("{}"),
		},
	}
	completed := runWatchTest(t, watchClientSet, db, []func(old *v1alpha1.Cluster, new *v1alpha1.Cluster){
		func(old *v1alpha1.Cluster, new *v1alpha1.Cluster) {
			assert.Nil(t, old)
			assert.Equal(t, v1alpha1.KubernetesInternalAPIServerAddr, new.Server)

			_, err := kubeclientset.CoreV1().Secrets(fakeNamespace).Create(t.Context(), clusterSecret, metav1.CreateOptions{})
			assert.NoError(t, err)
		},
		func(old *v1alpha1.Cluster, new *v1alpha1.Cluster) {
			assert.Nil(t, old)
			assert.Equal(t, "https://minikube", new.Server)

			assert.NoError(t, kubeclientset.CoreV1().Secrets(fakeNamespace).Delete(t.Context(), clusterSecret.Name, metav1.DeleteOptions{}))
		},
		func(old *v1alpha1.Cluster, new *v1alpha1.Cluster) {
			assert.Nil(t, new)
			// The delete event must carry the same server as the add event, which has no trailing slash.
			assert.Equal(t, "https://minikube", old.Server)
		},
	})
	assert.True(t, completed, "Failed due to timeout")
}

func TestWatchClusters_LocalClusterModifications(t *testing.T) {
	// !race:
	// Intermittent failure when running TestWatchClusters_LocalClusterModifications with -race, likely due to race condition
	// https://github.com/argoproj/argo-cd/issues/4755
	emptyArgoCDConfigMap := &corev1.ConfigMap{
		Name:      common.ArgoCDConfigMapName,
		Namespace: fakeNamespace,
		Labels: map[string]string{
			"app.kubernetes.io/part-of": "argocd",
		},
		Data: map[string]string{},
	}
	argoCDSecret := &corev1.Secret{
		Name:      common.ArgoCDSecretName,
		Namespace: fakeNamespace,
		Labels: map[string]string{
			"app.kubernetes.io/part-of": "argocd",
		},
		Data: map[string][]byte{
			"admin.password":   nil,
			"server.secretkey": nil,
		},
	}
	kubeclientset := fake.NewClientset(emptyArgoCDConfigMap, argoCDSecret)
	settingsManager := settings.NewSettingsManager(t.Context(), kubeclientset, fakeNamespace)
	watchClientSet := newWatchNotifyingClientSet(kubeclientset)
	db := NewDB(fakeNamespace, settingsManager, watchClientSet)
	completed := runWatchTest(t, watchClientSet, db, []func(old *v1alpha1.Cluster, new *v1alpha1.Cluster){
		func(old *v1alpha1.Cluster, new *v1alpha1.Cluster) {
			assert.Nil(t, old)
			assert.Equal(t, v1alpha1.KubernetesInternalAPIServerAddr, new.Server)

			_, err := db.CreateCluster(t.Context(), &v1alpha1.Cluster{
				Server: v1alpha1.KubernetesInternalAPIServerAddr,
				Name:   "some name",
			})
			assert.NoError(t, err)
		},
		func(old *v1alpha1.Cluster, new *v1alpha1.Cluster) {
			assert.NotNil(t, old)
			assert.Equal(t, v1alpha1.KubernetesInternalAPIServerAddr, new.Server)
			assert.Equal(t, "some name", new.Name)

			assert.NoError(t, db.DeleteCluster(t.Context(), v1alpha1.KubernetesInternalAPIServerAddr))
		},
		func(_ *v1alpha1.Cluster, new *v1alpha1.Cluster) {
			assert.Equal(t, v1alpha1.KubernetesInternalAPIServerAddr, new.Server)
			assert.Equal(t, "in-cluster", new.Name)
		},
	})
	assert.True(t, completed, "Failed due to timeout")
}

func TestWatchClusters_MissingServerSecretKey(t *testing.T) {
	// !race:
	// Intermittent failure when running with -race, likely due to race condition
	// https://github.com/argoproj/argo-cd/issues/4755
	emptyArgoCDConfigMap := &corev1.ConfigMap{
		Name:      common.ArgoCDConfigMapName,
		Namespace: fakeNamespace,
		Labels: map[string]string{
			"app.kubernetes.io/part-of": "argocd",
		},
		Data: map[string]string{},
	}
	argoCDSecretWithoutSecretKey := &corev1.Secret{
		Name:      common.ArgoCDSecretName,
		Namespace: fakeNamespace,
		Labels: map[string]string{
			"app.kubernetes.io/part-of": "argocd",
		},
		Data: map[string][]byte{
			"admin.password": nil,
		},
	}
	kubeclientset := fake.NewClientset(emptyArgoCDConfigMap, argoCDSecretWithoutSecretKey)
	settingsManager := settings.NewSettingsManager(t.Context(), kubeclientset, fakeNamespace)
	watchClientSet := newWatchNotifyingClientSet(kubeclientset)
	db := NewDB(fakeNamespace, settingsManager, watchClientSet)
	completed := runWatchTest(t, watchClientSet, db, []func(old *v1alpha1.Cluster, new *v1alpha1.Cluster){
		func(old *v1alpha1.Cluster, new *v1alpha1.Cluster) {
			assert.Nil(t, old)
			assert.Equal(t, v1alpha1.KubernetesInternalAPIServerAddr, new.Server)
		},
	})
	assert.True(t, completed, "WatchClusters should work even when server.secretkey is missing")
}

func TestWatchClusters_LocalClusterModificationsWhenDisabled(t *testing.T) {
	// !race:
	// Intermittent failure when running TestWatchClusters_LocalClusterModifications with -race, likely due to race condition
	// https://github.com/argoproj/argo-cd/issues/4755
	argoCDConfigMapWithInClusterServerAddressDisabled := &corev1.ConfigMap{
		Name:      common.ArgoCDConfigMapName,
		Namespace: fakeNamespace,
		Labels: map[string]string{
			"app.kubernetes.io/part-of": "argocd",
		},
		Data: map[string]string{"cluster.inClusterEnabled": "false"},
	}
	argoCDSecret := &corev1.Secret{
		Name:      common.ArgoCDSecretName,
		Namespace: fakeNamespace,
		Labels: map[string]string{
			"app.kubernetes.io/part-of": "argocd",
		},
		Data: map[string][]byte{
			"admin.password":   nil,
			"server.secretkey": nil,
		},
	}
	kubeclientset := fake.NewClientset(argoCDConfigMapWithInClusterServerAddressDisabled, argoCDSecret)
	settingsManager := settings.NewSettingsManager(t.Context(), kubeclientset, fakeNamespace)
	watchClientSet := newWatchNotifyingClientSet(kubeclientset)
	db := NewDB(fakeNamespace, settingsManager, watchClientSet)
	completed := runWatchTest(t, watchClientSet, db, []func(_ *v1alpha1.Cluster, _ *v1alpha1.Cluster){
		func(_ *v1alpha1.Cluster, _ *v1alpha1.Cluster) {
			assert.Fail(t, "The in-cluster should not be added when disabled")
		},
	})
	assert.False(t, completed, "Expecting the method to never complete because no cluster is ever added")
}

func TestWatchClusters_DefaultCABundle(t *testing.T) {
	caBundle := []byte(strings.TrimSpace(testutil.MustLoadFileToString("../../test/fixture/certs/argocd-test-ca.crt")))
	emptyArgoCDConfigMap := &corev1.ConfigMap{
		Name:      common.ArgoCDConfigMapName,
		Namespace: fakeNamespace,
		Labels: map[string]string{
			"app.kubernetes.io/part-of": "argocd",
		},
		Data: map[string]string{},
	}
	argoCDSecret := &corev1.Secret{
		Name:      common.ArgoCDSecretName,
		Namespace: fakeNamespace,
		Labels: map[string]string{
			"app.kubernetes.io/part-of": "argocd",
		},
		Data: map[string][]byte{
			"admin.password":   nil,
			"server.secretkey": nil,
		},
	}
	clusterCAConfigMap := &corev1.ConfigMap{
		Name:      common.ArgoCDClusterCAConfigMapName,
		Namespace: fakeNamespace,
		Labels: map[string]string{
			"app.kubernetes.io/part-of": "argocd",
		},
		Data: map[string]string{
			common.ArgoCDClusterCAConfigMapKey: string(caBundle),
		},
	}
	kubeclientset := fake.NewClientset(emptyArgoCDConfigMap, argoCDSecret, clusterCAConfigMap)
	settingsManager := settings.NewSettingsManager(t.Context(), kubeclientset, fakeNamespace)
	watchClientSet := newWatchNotifyingClientSet(kubeclientset)
	db := NewDB(fakeNamespace, settingsManager, watchClientSet)
	completed := runWatchTest(t, watchClientSet, db, []func(old *v1alpha1.Cluster, new *v1alpha1.Cluster){
		func(old *v1alpha1.Cluster, new *v1alpha1.Cluster) {
			assert.Nil(t, old)
			assert.Equal(t, v1alpha1.KubernetesInternalAPIServerAddr, new.Server)
			assert.Equal(t, caBundle, new.DefaultCABundle)

			_, err := db.CreateCluster(t.Context(), &v1alpha1.Cluster{
				Server: "https://minikube",
				Name:   "minikube",
			})
			assert.NoError(t, err)
		},
		func(old *v1alpha1.Cluster, new *v1alpha1.Cluster) {
			assert.Nil(t, old)
			assert.Equal(t, "https://minikube", new.Server)
			assert.Equal(t, caBundle, new.DefaultCABundle, "added clusters must carry the default bundle")

			_, err := db.UpdateCluster(t.Context(), &v1alpha1.Cluster{
				Server: "https://minikube",
				Name:   "minikube-renamed",
			})
			assert.NoError(t, err)
		},
		func(old *v1alpha1.Cluster, new *v1alpha1.Cluster) {
			assert.Equal(t, "https://minikube", new.Server)
			assert.Equal(t, "minikube-renamed", new.Name)
			assert.Equal(t, caBundle, old.DefaultCABundle)
			assert.Equal(t, caBundle, new.DefaultCABundle, "modified clusters must carry the default bundle so the controller rebuilds a REST config that still trusts it")
		},
	})
	assert.True(t, completed, "Failed due to timeout")
}
