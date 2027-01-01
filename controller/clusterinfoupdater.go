package controller

import (
	"context"
	"slices"
	"time"

	"github.com/argoproj/argo-cd/v3/common"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/cache"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/kube"
	log "github.com/sirupsen/logrus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/argoproj/argo-cd/v3/util/env"

	"github.com/argoproj/argo-cd/v3/controller/metrics"
	appv1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/pkg/client/listers/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/util/argo"
	appstatecache "github.com/argoproj/argo-cd/v3/util/cache/appstate"
	"github.com/argoproj/argo-cd/v3/util/db"
)

const (
	defaultSecretUpdateInterval = 10 * time.Second

	EnvClusterInfoTimeout = "ARGO_CD_UPDATE_CLUSTER_INFO_TIMEOUT"
)

var clusterInfoTimeout = env.ParseDurationFromEnv(EnvClusterInfoTimeout, defaultSecretUpdateInterval, defaultSecretUpdateInterval, 1*time.Minute)

type clusterInfoUpdater struct {
	infoSource    metrics.HasClustersInfo
	db            db.ArgoDB
	appLister     v1alpha1.ApplicationNamespaceLister
	cache         *appstatecache.Cache
	clusterFilter func(cluster *appv1.Cluster) bool
	projGetter    func(app *appv1.Application) (*appv1.AppProject, error)
	namespace     string
	lastUpdated   time.Time
	// skipClustersWithoutApps leaves clusters that none of this controller's applications target to the
	// controller that runs those applications, since every controller writes to the same cluster info.
	skipClustersWithoutApps bool
}

func NewClusterInfoUpdater(
	infoSource metrics.HasClustersInfo,
	db db.ArgoDB,
	appLister v1alpha1.ApplicationNamespaceLister,
	cache *appstatecache.Cache,
	clusterFilter func(cluster *appv1.Cluster) bool,
	projGetter func(app *appv1.Application) (*appv1.AppProject, error),
	namespace string,
) *clusterInfoUpdater {
	return &clusterInfoUpdater{infoSource, db, appLister, cache, clusterFilter, projGetter, namespace, time.Time{}, false}
}

func (c *clusterInfoUpdater) Run(ctx context.Context) {
	c.updateClusters()
	ticker := time.NewTicker(clusterInfoTimeout)
	for {
		select {
		case <-ctx.Done():
			ticker.Stop()
			return
		case <-ticker.C:
			c.updateClusters()
		}
	}
}

func (c *clusterInfoUpdater) updateClusters() {
	if time.Since(c.lastUpdated) < clusterInfoTimeout {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), clusterInfoTimeout)
	defer func() {
		cancel()
		c.lastUpdated = time.Now()
	}()

	infoByServer := make(map[string]*cache.ClusterInfo)
	clustersInfo := c.infoSource.GetClustersInfo()
	for i := range clustersInfo {
		info := clustersInfo[i]
		infoByServer[info.Server] = &info
	}
	clusters, err := c.db.ListClusters(ctx)
	if err != nil {
		log.Warnf("Failed to save clusters info: %v", err)
		return
	}
	var clustersFiltered []appv1.Cluster
	if c.clusterFilter == nil {
		clustersFiltered = clusters.Items
	} else {
		for i := range clusters.Items {
			if c.clusterFilter(&clusters.Items[i]) {
				clustersFiltered = append(clustersFiltered, clusters.Items[i])
			}
		}
	}
	// Nothing to update, so don't walk the applications.
	var appCountByServer map[string]int64
	if len(clustersFiltered) > 0 {
		apps, err := c.appLister.List(labels.Everything())
		if err != nil {
			log.Warnf("Failed to fetch the apps list to save clusters info: %v", err)
			return
		}
		// Resolve every application's destination once per tick, not once per cluster.
		appCountByServer = c.countAppsByDestinationServer(ctx, apps)
		if c.skipClustersWithoutApps {
			clustersFiltered = slices.DeleteFunc(clustersFiltered, func(cluster appv1.Cluster) bool {
				return appCountByServer[cluster.Server] == 0
			})
		}
	}

	_ = kube.RunAllAsync(len(clustersFiltered), func(i int) error {
		cluster := clustersFiltered[i]
		clusterInfo := infoByServer[cluster.Server]
		if err := c.updateClusterInfo(cluster, clusterInfo, appCountByServer[cluster.Server]); err != nil {
			log.Warnf("Failed to save cluster info: %v", err)
		} else if err := updateClusterLabels(ctx, clusterInfo, cluster, c.db.UpdateCluster); err != nil {
			log.Warnf("Failed to update cluster labels: %v", err)
		}
		return nil
	})
	log.Debugf("Successfully saved info of %d clusters", len(clustersFiltered))
}

// countAppsByDestinationServer returns the number of applications targeting each destination
// server. An application is skipped if its project can't be resolved, the project doesn't permit
// its namespace, or the destination doesn't resolve.
func (c *clusterInfoUpdater) countAppsByDestinationServer(ctx context.Context, apps []*appv1.Application) map[string]int64 {
	appCountByServer := make(map[string]int64)
	for _, a := range apps {
		if c.projGetter != nil {
			proj, err := c.projGetter(a)
			if err != nil || !proj.IsAppNamespacePermitted(a, c.namespace) {
				continue
			}
		}
		destServer, err := argo.GetDestinationServer(ctx, a.Spec.Destination, c.db)
		if err != nil {
			continue
		}
		appCountByServer[destServer]++
	}
	return appCountByServer
}

func (c *clusterInfoUpdater) updateClusterInfo(cluster appv1.Cluster, info *cache.ClusterInfo, appCount int64) error {
	updated := getUpdatedClusterInfo(appCount, info, metav1.Now())
	return c.cache.SetClusterInfo(cluster.Server, &updated)
}

func getUpdatedClusterInfo(appCount int64, info *cache.ClusterInfo, now metav1.Time) appv1.ClusterInfo {
	clusterInfo := appv1.ClusterInfo{
		ConnectionState:   appv1.ConnectionState{ModifiedAt: &now},
		ApplicationsCount: appCount,
	}
	if info != nil {
		clusterInfo.ServerVersion = info.K8SVersion
		clusterInfo.APIVersions = argo.APIResourcesToStrings(info.APIResources, true)
		switch {
		case info.LastCacheSyncTime == nil:
			clusterInfo.ConnectionState.Status = appv1.ConnectionStatusUnknown
		case info.SyncError == nil:
			clusterInfo.ConnectionState.Status = appv1.ConnectionStatusSuccessful
			syncTime := metav1.NewTime(*info.LastCacheSyncTime)
			clusterInfo.CacheInfo.LastCacheSyncTime = &syncTime
			clusterInfo.CacheInfo.APIsCount = int64(info.APIsCount)
			clusterInfo.CacheInfo.ResourcesCount = int64(info.ResourcesCount)
		default:
			clusterInfo.ConnectionState.Status = appv1.ConnectionStatusFailed
			clusterInfo.ConnectionState.Message = info.SyncError.Error()
		}
	} else {
		clusterInfo.ConnectionState.Status = appv1.ConnectionStatusUnknown
		if appCount == 0 {
			clusterInfo.ConnectionState.Message = "Cluster has no applications and is not being monitored."
		}
	}

	return clusterInfo
}

func updateClusterLabels(ctx context.Context, clusterInfo *cache.ClusterInfo, cluster appv1.Cluster, updateCluster func(context.Context, *appv1.Cluster) (*appv1.Cluster, error)) error {
	if clusterInfo != nil && cluster.Labels[common.LabelKeyAutoLabelClusterInfo] == "true" && cluster.Labels[common.LabelKeyClusterKubernetesVersion] != clusterInfo.K8SVersion {
		cluster.Labels[common.LabelKeyClusterKubernetesVersion] = clusterInfo.K8SVersion
		_, err := updateCluster(ctx, &cluster)
		return err
	}

	return nil
}
