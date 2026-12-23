package application

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"golang.org/x/sync/errgroup"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/argoproj/argo-cd/v3/pkg/apiclient/application"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	applisters "github.com/argoproj/argo-cd/v3/pkg/client/listers/application/v1alpha1"
)

// ListOrphanedResources returns cached orphan references and health for visible applications.
func (s *Server) ListOrphanedResources(ctx context.Context, q *application.ApplicationQuery) (*application.OrphanedResourcesResponse, error) {
	query := *q
	query.Fields = new("items.metadata.name,items.metadata.namespace,items.spec.project")
	apps, err := s.List(ctx, &query)
	if err != nil {
		return nil, err
	}

	projects, err := applisters.NewAppProjectLister(s.projInformer.GetIndexer()).AppProjects(s.ns).List(labels.Everything())
	if err != nil {
		return nil, fmt.Errorf("listing projects: %w", err)
	}
	monitored := make(map[string]*v1alpha1.AppProject)
	for _, project := range projects {
		if project.Spec.OrphanedResources != nil {
			monitored[project.Name] = project
		}
	}

	trees := make(map[string]*v1alpha1.ApplicationTree)
	var mu sync.Mutex
	reads, readCtx := errgroup.WithContext(ctx)
	reads.SetLimit(8)
	for i := range apps.Items {
		if readCtx.Err() != nil {
			break
		}
		app := &apps.Items[i]
		project := monitored[app.Spec.GetProject()]
		if project == nil || !project.IsAppNamespacePermitted(app, s.ns) {
			continue
		}
		reads.Go(func() error {
			if err := readCtx.Err(); err != nil {
				return err
			}
			// Read directly: a cache miss must not trigger reconciliation.
			var tree v1alpha1.ApplicationTree
			err := s.cache.GetAppResourcesTree(app.InstanceName(s.ns), &tree)
			if errors.Is(err, ErrCacheMiss) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("getting resource tree for %s: %w", app.QualifiedName(), err)
			}
			if len(tree.OrphanedNodes) == 0 {
				return nil
			}
			for j := range tree.OrphanedNodes {
				node := &tree.OrphanedNodes[j]
				*node = v1alpha1.ResourceNode{ResourceRef: node.ResourceRef, Health: node.Health}
			}
			mu.Lock()
			trees[app.QualifiedName()] = &v1alpha1.ApplicationTree{OrphanedNodes: tree.OrphanedNodes}
			mu.Unlock()
			return nil
		})
	}
	if err := reads.Wait(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &application.OrphanedResourcesResponse{Items: trees}, nil
}
