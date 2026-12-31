package scm_provider

import (
	"crypto/x509"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gitlab "gitlab.com/gitlab-org/api/client-go"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
)

func gitlabMockHandler(t *testing.T) func(http.ResponseWriter, *http.Request) {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.RequestURI {
		case "/api/v4":
		case "/api/v4/groups/test-argocd-proton/projects?include_subgroups=false&per_page=100", "/api/v4/groups/test-argocd-proton/projects?include_subgroups=false&per_page=100&topic=&with_shared=false", "/api/v4/groups/test-argocd-proton/projects?archived=false&include_subgroups=false&per_page=100", "/api/v4/groups/test-argocd-proton/projects?archived=false&include_subgroups=false&per_page=100&topic=&with_shared=false":
			_, err := io.WriteString(w, `[{
				"id": 27084533,
				"description": "",
				"name": "argocd",
				"name_with_namespace": "test argocd proton / argocd",
				"path": "argocd",
				"path_with_namespace": "test-argocd-proton/argocd",
				"created_at": "2021-06-01T17:30:44.724Z",
				"default_branch": "master",
				"tag_list": [
					"test-topic"
				],
				"topics": [
					"test-topic"
				],
				"ssh_url_to_repo": "git@gitlab.com:test-argocd-proton/argocd.git",
				"http_url_to_repo": "https://gitlab.com/test-argocd-proton/argocd.git",
				"web_url": "https://gitlab.com/test-argocd-proton/argocd",
				"readme_url": null,
				"avatar_url": null,
				"forks_count": 0,
				"star_count": 0,
				"last_activity_at": "2021-06-04T08:19:51.656Z",
				"namespace": {
					"id": 12258515,
					"name": "test argocd proton",
					"path": "test-argocd-proton",
					"kind": "gro* Connection #0 to host gitlab.com left intact up ",
					"full_path ": "test - argocd - proton ",
					"parent_id ": null,
					"avatar_url ": null,
					"web_url ": "https: //gitlab.com/groups/test-argocd-proton"
				},
				"container_registry_image_prefix": "registry.gitlab.com/test-argocd-proton/argocd",
				"_links": {
					"self": "https://gitlab.com/api/v4/projects/27084533",
					"issues": "https://gitlab.com/api/v4/projects/27084533/issues",
					"merge_requests": "https://gitlab.com/api/v4/projects/27084533/merge_requests",
					"repo_branches": "https://gitlab.com/api/v4/projects/27084533/repository/branches",
					"labels": "https://gitlab.com/api/v4/projects/27084533/labels",
					"events": "https://gitlab.com/api/v4/projects/27084533/events",
					"members": "https://gitlab.com/api/v4/projects/27084533/members",
					"cluster_agents": "https://gitlab.com/api/v4/projects/27084533/cluster_agents"
				},
				"packages_enabled": true,
				"empty_repo": false,
				"archived": false,
				"visibility": "public",
				"resolve_outdated_diff_discussions": false,
				"container_expiration_policy": {
					"cadence": "1d",
					"enabled": false,
					"keep_n": 10,
					"older_than": "90d",
					"name_regex": ".*",
					"name_regex_keep": null,
					"next_run_at": "2021-06-02T17:30:44.740Z"
				},
				"issues_enabled": true,
				"merge_requests_enabled": true,
				"wiki_enabled": true,
				"jobs_enabled": true,
				"snippets_enabled": true,
				"container_registry_enabled": true,
				"service_desk_enabled": true,
				"can_create_merge_request_in": false,
				"issues_access_level": "enabled",
				"repository_access_level": "enabled",
				"merge_requests_access_level": "enabled",
				"forking_access_level": "enabled",
				"wiki_access_level": "enabled",
				"builds_access_level": "enabled",
				"snippets_access_level": "enabled",
				"pages_access_level": "enabled",
				"operations_access_level": "enabled",
				"analytics_access_level": "enabled",
				"container_registry_access_level": "enabled",
				"security_and_compliance_access_level": "private",
				"emails_disabled": null,
				"shared_runners_enabled": true,
				"lfs_enabled": true,
				"creator_id": 2378866,
				"import_status": "none",
				"open_issues_count": 0,
				"ci_default_git_depth": 50,
				"ci_forward_deployment_enabled": true,
				"ci_job_token_scope_enabled": false,
				"public_jobs": true,
				"build_timeout": 3600,
				"auto_cancel_pending_pipelines": "enabled",
				"ci_config_path": "",
				"shared_with_groups": [],
				"only_allow_merge_if_pipeline_succeeds": false,
				"allow_merge_on_skipped_pipeline": null,
				"restrict_user_defined_variables": false,
				"request_access_enabled": true,
				"only_allow_merge_if_all_discussions_are_resolved": false,
				"remove_source_branch_after_merge": true,
				"printing_merge_request_link_enabled": true,
				"merge_method": "merge",
				"squash_option": "default_off",
				"suggestion_commit_message": null,
				"merge_commit_template": null,
				"squash_commit_template": null,
				"auto_devops_enabled": false,
				"auto_devops_deploy_strategy": "continuous",
				"autoclose_referenced_issues": true,
				"keep_latest_artifact": true,
				"runner_token_expiration_interval": null,
				"approvals_before_merge": 0,
				"mirror": false,
				"external_authorization_classification_label": "",
				"marked_for_deletion_at": null,
				"marked_for_deletion_on": null,
				"requirements_enabled": true,
				"requirements_access_level": "enabled",
				"security_and_compliance_enabled": false,
				"compliance_frameworks": [],
				"issues_template": null,
				"merge_requests_template": null,
				"merge_pipelines_enabled": false,
				"merge_trains_enabled": false
			}]`)
			if err != nil {
				t.Fail()
			}
		case "/api/v4/groups/test-argocd-proton/projects?archived=true&include_subgroups=false&per_page=100", "/api/v4/groups/test-argocd-proton/projects?archived=true&include_subgroups=false&per_page=100&topic=&with_shared=false":
			_, err := io.WriteString(w, `[{
				"id": 27084533,
				"description": "",
				"name": "argocd",
				"name_with_namespace": "test argocd proton / argocd",
				"path": "argocd",
				"path_with_namespace": "test-argocd-proton/argocd",
				"created_at": "2021-06-01T17:30:44.724Z",
				"default_branch": "master",
				"tag_list": [],
				"topics": [],
				"ssh_url_to_repo": "git@gitlab.com:test-argocd-proton/argocd.git",
				"http_url_to_repo": "https://gitlab.com/test-argocd-proton/argocd.git",
				"web_url": "https://gitlab.com/test-argocd-proton/argocd",
				"readme_url": null,
				"avatar_url": null,
				"forks_count": 0,
				"star_count": 0,
				"last_activity_at": "2021-06-04T08:19:51.656Z",
				"namespace": {
					"id": 12258515,
					"name": "test argocd proton",
					"path": "test-argocd-proton",
					"kind": "gro* Connection #0 to host gitlab.com left intact up ",
					"full_path ": "test - argocd - proton ",
					"parent_id ": null,
					"avatar_url ": null,
					"web_url ": "https: //gitlab.com/groups/test-argocd-proton"
				},
				"container_registry_image_prefix": "registry.gitlab.com/test-argocd-proton/argocd",
				"_links": {
					"self": "https://gitlab.com/api/v4/projects/27084533",
					"issues": "https://gitlab.com/api/v4/projects/27084533/issues",
					"merge_requests": "https://gitlab.com/api/v4/projects/27084533/merge_requests",
					"repo_branches": "https://gitlab.com/api/v4/projects/27084533/repository/branches",
					"labels": "https://gitlab.com/api/v4/projects/27084533/labels",
					"events": "https://gitlab.com/api/v4/projects/27084533/events",
					"members": "https://gitlab.com/api/v4/projects/27084533/members",
					"cluster_agents": "https://gitlab.com/api/v4/projects/27084533/cluster_agents"
				},
				"packages_enabled": true,
				"empty_repo": false,
				"archived": false,
				"visibility": "public",
				"resolve_outdated_diff_discussions": false,
				"container_expiration_policy": {
					"cadence": "1d",
					"enabled": false,
					"keep_n": 10,
					"older_than": "90d",
					"name_regex": ".*",
					"name_regex_keep": null,
					"next_run_at": "2021-06-02T17:30:44.740Z"
				},
				"issues_enabled": true,
				"merge_requests_enabled": true,
				"wiki_enabled": true,
				"jobs_enabled": true,
				"snippets_enabled": true,
				"container_registry_enabled": true,
				"service_desk_enabled": true,
				"can_create_merge_request_in": false,
				"issues_access_level": "enabled",
				"repository_access_level": "enabled",
				"merge_requests_access_level": "enabled",
				"forking_access_level": "enabled",
				"wiki_access_level": "enabled",
				"builds_access_level": "enabled",
				"snippets_access_level": "enabled",
				"pages_access_level": "enabled",
				"operations_access_level": "enabled",
				"analytics_access_level": "enabled",
				"container_registry_access_level": "enabled",
				"security_and_compliance_access_level": "private",
				"emails_disabled": null,
				"shared_runners_enabled": true,
				"lfs_enabled": true,
				"creator_id": 2378866,
				"import_status": "none",
				"open_issues_count": 0,
				"ci_default_git_depth": 50,
				"ci_forward_deployment_enabled": true,
				"ci_job_token_scope_enabled": false,
				"public_jobs": true,
				"build_timeout": 3600,
				"auto_cancel_pending_pipelines": "enabled",
				"ci_config_path": "",
				"shared_with_groups": [],
				"only_allow_merge_if_pipeline_succeeds": false,
				"allow_merge_on_skipped_pipeline": null,
				"restrict_user_defined_variables": false,
				"request_access_enabled": true,
				"only_allow_merge_if_all_discussions_are_resolved": false,
				"remove_source_branch_after_merge": true,
				"printing_merge_request_link_enabled": true,
				"merge_method": "merge",
				"squash_option": "default_off",
				"suggestion_commit_message": null,
				"merge_commit_template": null,
				"squash_commit_template": null,
				"auto_devops_enabled": false,
				"auto_devops_deploy_strategy": "continuous",
				"autoclose_referenced_issues": true,
				"keep_latest_artifact": true,
				"runner_token_expiration_interval": null,
				"approvals_before_merge": 0,
				"mirror": false,
				"external_authorization_classification_label": "",
				"marked_for_deletion_at": null,
				"marked_for_deletion_on": null,
				"requirements_enabled": true,
				"requirements_access_level": "enabled",
				"security_and_compliance_enabled": false,
				"compliance_frameworks": [],
				"issues_template": null,
				"merge_requests_template": null,
				"merge_pipelines_enabled": false,
				"merge_trains_enabled": false
			},
			{
				"id": 56522142,
				"description": "",
				"name": "another-repo",
				"name_with_namespace": "test argocd proton / another-repo",
				"path": "another-repo",
				"path_with_namespace": "test-argocd-proton/another-repo",
				"created_at": "2022-09-13T12:10:14.722Z",
				"default_branch": "master",
				"tag_list": [
					"test-topic"
				],
				"topics": [
					"test-topic"
				],
				"ssh_url_to_repo": "git@gitlab.com:test-argocd-proton/another-repo.git",
				"http_url_to_repo": "https://gitlab.com/test-argocd-proton/another-repo.git",
				"web_url": "https://gitlab.com/test-argocd-proton/another-repo",
				"readme_url": null,
				"avatar_url": null,
				"forks_count": 0,
				"star_count": 0,
				"last_activity_at": "2021-06-04T08:19:51.656Z",
				"namespace": {
					"id": 12258515,
					"name": "test argocd proton",
					"path": "test-argocd-proton",
					"kind": "gro* Connection #0 to host gitlab.com left intact up ",
					"full_path ": "test - argocd - proton ",
					"parent_id ": null,
					"avatar_url ": null,
					"web_url ": "https: //gitlab.com/groups/test-argocd-proton"
				},
				"container_registry_image_prefix": "registry.gitlab.com/test-argocd-proton/another-repo",
				"_links": {
					"self": "https://gitlab.com/api/v4/projects/56522142",
					"issues": "https://gitlab.com/api/v4/projects/56522142/issues",
					"merge_requests": "https://gitlab.com/api/v4/projects/56522142/merge_requests",
					"repo_branches": "https://gitlab.com/api/v4/projects/56522142/repository/branches",
					"labels": "https://gitlab.com/api/v4/projects/56522142/labels",
					"events": "https://gitlab.com/api/v4/projects/56522142/events",
					"members": "https://gitlab.com/api/v4/projects/56522142/members",
					"cluster_agents": "https://gitlab.com/api/v4/projects/56522142/cluster_agents"
				},
				"packages_enabled": true,
				"empty_repo": false,
				"archived": true,
				"visibility": "public",
				"resolve_outdated_diff_discussions": false,
				"container_expiration_policy": {
					"cadence": "1d",
					"enabled": false,
					"keep_n": 10,
					"older_than": "90d",
					"name_regex": ".*",
					"name_regex_keep": null,
					"next_run_at": "2021-06-02T17:30:44.740Z"
				},
				"issues_enabled": true,
				"merge_requests_enabled": true,
				"wiki_enabled": true,
				"jobs_enabled": true,
				"snippets_enabled": true,
				"container_registry_enabled": true,
				"service_desk_enabled": true,
				"can_create_merge_request_in": false,
				"issues_access_level": "enabled",
				"repository_access_level": "enabled",
				"merge_requests_access_level": "enabled",
				"forking_access_level": "enabled",
				"wiki_access_level": "enabled",
				"builds_access_level": "enabled",
				"snippets_access_level": "enabled",
				"pages_access_level": "enabled",
				"operations_access_level": "enabled",
				"analytics_access_level": "enabled",
				"container_registry_access_level": "enabled",
				"security_and_compliance_access_level": "private",
				"emails_disabled": null,
				"shared_runners_enabled": true,
				"lfs_enabled": true,
				"creator_id": 2378866,
				"import_status": "none",
				"open_issues_count": 0,
				"ci_default_git_depth": 50,
				"ci_forward_deployment_enabled": true,
				"ci_job_token_scope_enabled": false,
				"public_jobs": true,
				"build_timeout": 3600,
				"auto_cancel_pending_pipelines": "enabled",
				"ci_config_path": "",
				"shared_with_groups": [],
				"only_allow_merge_if_pipeline_succeeds": false,
				"allow_merge_on_skipped_pipeline": null,
				"restrict_user_defined_variables": false,
				"request_access_enabled": true,
				"only_allow_merge_if_all_discussions_are_resolved": false,
				"remove_source_branch_after_merge": true,
				"printing_merge_request_link_enabled": true,
				"merge_method": "merge",
				"squash_option": "default_off",
				"suggestion_commit_message": null,
				"merge_commit_template": null,
				"squash_commit_template": null,
				"auto_devops_enabled": false,
				"auto_devops_deploy_strategy": "continuous",
				"autoclose_referenced_issues": true,
				"keep_latest_artifact": true,
				"runner_token_expiration_interval": null,
				"approvals_before_merge": 0,
				"mirror": false,
				"external_authorization_classification_label": "",
				"marked_for_deletion_at": null,
				"marked_for_deletion_on": null,
				"requirements_enabled": true,
				"requirements_access_level": "enabled",
				"security_and_compliance_enabled": false,
				"compliance_frameworks": [],
				"issues_template": null,
				"merge_requests_template": null,
				"merge_pipelines_enabled": false,
				"merge_trains_enabled": false
			}]`)
			if err != nil {
				t.Fail()
			}
		case "/api/v4/groups/test-argocd-proton/projects?include_subgroups=true&per_page=100&topic=&with_shared=false":
			_, err := io.WriteString(w, `[{
				"id": 27084533,
				"description": "",
				"name": "argocd",
				"name_with_namespace": "test argocd proton / argocd",
				"path": "argocd",
				"path_with_namespace": "test-argocd-proton/argocd",
				"created_at": "2021-06-01T17:30:44.724Z",
				"default_branch": "master",
				"tag_list": [
					"test-topic",
					"specific-topic"
				],
				"topics": [
					"test-topic",
					"specific-topic"
				],
				"ssh_url_to_repo": "git@gitlab.com:test-argocd-proton/argocd.git",
				"http_url_to_repo": "https://gitlab.com/test-argocd-proton/argocd.git",
				"web_url": "https://gitlab.com/test-argocd-proton/argocd",
				"readme_url": null,
				"avatar_url": null,
				"forks_count": 0,
				"star_count": 0,
				"last_activity_at": "2021-06-04T08:19:51.656Z",
				"namespace": {
					"id": 12258515,
					"name": "test argocd proton",
					"path": "test-argocd-proton",
					"kind": "gro* Connection #0 to host gitlab.com left intact up ",
					"full_path ": "test - argocd - proton ",
					"parent_id ": null,
					"avatar_url ": null,
					"web_url ": "https: //gitlab.com/groups/test-argocd-proton"
				},
				"container_registry_image_prefix": "registry.gitlab.com/test-argocd-proton/argocd",
				"_links": {
					"self": "https://gitlab.com/api/v4/projects/27084533",
					"issues": "https://gitlab.com/api/v4/projects/27084533/issues",
					"merge_requests": "https://gitlab.com/api/v4/projects/27084533/merge_requests",
					"repo_branches": "https://gitlab.com/api/v4/projects/27084533/repository/branches",
					"labels": "https://gitlab.com/api/v4/projects/27084533/labels",
					"events": "https://gitlab.com/api/v4/projects/27084533/events",
					"members": "https://gitlab.com/api/v4/projects/27084533/members",
					"cluster_agents": "https://gitlab.com/api/v4/projects/27084533/cluster_agents"
				},
				"packages_enabled": true,
				"empty_repo": false,
				"archived": false,
				"visibility": "public",
				"resolve_outdated_diff_discussions": false,
				"container_expiration_policy": {
					"cadence": "1d",
					"enabled": false,
					"keep_n": 10,
					"older_than": "90d",
					"name_regex": ".*",
					"name_regex_keep": null,
					"next_run_at": "2021-06-02T17:30:44.740Z"
				},
				"issues_enabled": true,
				"merge_requests_enabled": true,
				"wiki_enabled": true,
				"jobs_enabled": true,
				"snippets_enabled": true,
				"container_registry_enabled": true,
				"service_desk_enabled": true,
				"can_create_merge_request_in": false,
				"issues_access_level": "enabled",
				"repository_access_level": "enabled",
				"merge_requests_access_level": "enabled",
				"forking_access_level": "enabled",
				"wiki_access_level": "enabled",
				"builds_access_level": "enabled",
				"snippets_access_level": "enabled",
				"pages_access_level": "enabled",
				"operations_access_level": "enabled",
				"analytics_access_level": "enabled",
				"container_registry_access_level": "enabled",
				"security_and_compliance_access_level": "private",
				"emails_disabled": null,
				"shared_runners_enabled": true,
				"lfs_enabled": true,
				"creator_id": 2378866,
				"import_status": "none",
				"open_issues_count": 0,
				"ci_default_git_depth": 50,
				"ci_forward_deployment_enabled": true,
				"ci_job_token_scope_enabled": false,
				"public_jobs": true,
				"build_timeout": 3600,
				"auto_cancel_pending_pipelines": "enabled",
				"ci_config_path": "",
				"shared_with_groups": [],
				"only_allow_merge_if_pipeline_succeeds": false,
				"allow_merge_on_skipped_pipeline": null,
				"restrict_user_defined_variables": false,
				"request_access_enabled": true,
				"only_allow_merge_if_all_discussions_are_resolved": false,
				"remove_source_branch_after_merge": true,
				"printing_merge_request_link_enabled": true,
				"merge_method": "merge",
				"squash_option": "default_off",
				"suggestion_commit_message": null,
				"merge_commit_template": null,
				"squash_commit_template": null,
				"auto_devops_enabled": false,
				"auto_devops_deploy_strategy": "continuous",
				"autoclose_referenced_issues": true,
				"keep_latest_artifact": true,
				"runner_token_expiration_interval": null,
				"approvals_before_merge": 0,
				"mirror": false,
				"external_authorization_classification_label": "",
				"marked_for_deletion_at": null,
				"marked_for_deletion_on": null,
				"requirements_enabled": true,
				"requirements_access_level": "enabled",
				"security_and_compliance_enabled": false,
				"compliance_frameworks": [],
				"issues_template": null,
				"merge_requests_template": null,
				"merge_pipelines_enabled": false,
				"merge_trains_enabled": false
			},
			{
				"id": 27084538,
				"description": "This is a Project from a Subgroup",
				"name": "argocd-subgroup",
				"name_with_namespace": "test argocd proton / subgroup / argocd-subgroup",
				"path": "argocd-subgroup",
				"path_with_namespace": "test-argocd-proton/subgroup/argocd-subgroup",
				"created_at": "2021-06-01T17:30:44.724Z",
				"default_branch": "master",
				"tag_list": [
					"test-topic"
				],
				"topics": [
					"test-topic"
				],
				"ssh_url_to_repo": "git@gitlab.com:test-argocd-proton/subgroup/argocd-subgroup.git",
				"http_url_to_repo": "https://gitlab.com/test-argocd-proton/subgroup/argocd-subgroup.git",
				"web_url": "https://gitlab.com/test-argocd-proton/subgroup/argocd-subgroup",
				"readme_url": null,
				"avatar_url": null,
				"forks_count": 0,
				"star_count": 0,
				"last_activity_at": "2021-06-04T08:19:51.656Z",
				"namespace": {
					"id": 12258542,
					"name": "subgroup",
					"path": "subgroup",
					"kind": "group ",
					"full_path ": "test-argocd-proton/subgroup",
					"parent_id ": 12258515,
					"avatar_url ": null,
					"web_url ": "https: //gitlab.com/groups/test-argocd-proton/subgroup"
				},
				"container_registry_image_prefix": "registry.gitlab.com/test-argocd-proton/subgroup/argocd",
				"_links": {
					"self": "https://gitlab.com/api/v4/projects/27084538",
					"issues": "https://gitlab.com/api/v4/projects/27084538/issues",
					"merge_requests": "https://gitlab.com/api/v4/projects/27084538/merge_requests",
					"repo_branches": "https://gitlab.com/api/v4/projects/27084538/repository/branches",
					"labels": "https://gitlab.com/api/v4/projects/27084538/labels",
					"events": "https://gitlab.com/api/v4/projects/27084538/events",
					"members": "https://gitlab.com/api/v4/projects/27084538/members",
					"cluster_agents": "https://gitlab.com/api/v4/projects/27084538/cluster_agents"
				},
				"packages_enabled": true,
				"empty_repo": false,
				"archived": false,
				"visibility": "public",
				"resolve_outdated_diff_discussions": false,
				"container_expiration_policy": {
					"cadence": "1d",
					"enabled": false,
					"keep_n": 10,
					"older_than": "90d",
					"name_regex": ".*",
					"name_regex_keep": null,
					"next_run_at": "2021-06-02T17:30:44.740Z"
				},
				"issues_enabled": true,
				"merge_requests_enabled": true,
				"wiki_enabled": true,
				"jobs_enabled": true,
				"snippets_enabled": true,
				"container_registry_enabled": true,
				"service_desk_enabled": true,
				"can_create_merge_request_in": false,
				"issues_access_level": "enabled",
				"repository_access_level": "enabled",
				"merge_requests_access_level": "enabled",
				"forking_access_level": "enabled",
				"wiki_access_level": "enabled",
				"builds_access_level": "enabled",
				"snippets_access_level": "enabled",
				"pages_access_level": "enabled",
				"operations_access_level": "enabled",
				"analytics_access_level": "enabled",
				"container_registry_access_level": "enabled",
				"security_and_compliance_access_level": "private",
				"emails_disabled": null,
				"shared_runners_enabled": true,
				"lfs_enabled": true,
				"creator_id": 2378866,
				"import_status": "none",
				"open_issues_count": 0,
				"ci_default_git_depth": 50,
				"ci_forward_deployment_enabled": true,
				"ci_job_token_scope_enabled": false,
				"public_jobs": true,
				"build_timeout": 3600,
				"auto_cancel_pending_pipelines": "enabled",
				"ci_config_path": "",
				"shared_with_groups": [],
				"only_allow_merge_if_pipeline_succeeds": false,
				"allow_merge_on_skipped_pipeline": null,
				"restrict_user_defined_variables": false,
				"request_access_enabled": true,
				"only_allow_merge_if_all_discussions_are_resolved": false,
				"remove_source_branch_after_merge": true,
				"printing_merge_request_link_enabled": true,
				"merge_method": "merge",
				"squash_option": "default_off",
				"suggestion_commit_message": null,
				"merge_commit_template": null,
				"squash_commit_template": null,
				"auto_devops_enabled": false,
				"auto_devops_deploy_strategy": "continuous",
				"autoclose_referenced_issues": true,
				"keep_latest_artifact": true,
				"runner_token_expiration_interval": null,
				"approvals_before_merge": 0,
				"mirror": false,
				"external_authorization_classification_label": "",
				"marked_for_deletion_at": null,
				"marked_for_deletion_on": null,
				"requirements_enabled": true,
				"requirements_access_level": "enabled",
				"security_and_compliance_enabled": false,
				"compliance_frameworks": [],
				"issues_template": null,
				"merge_requests_template": null,
				"merge_pipelines_enabled": false,
				"merge_trains_enabled": false
			}
			]`)
			if err != nil {
				t.Fail()
			}
		case "/api/v4/groups/test-argocd-proton/projects?include_subgroups=false&per_page=100&topic=specific-topic&with_shared=false":
			_, err := io.WriteString(w, `[{
				"id": 27084533,
				"description": "",
				"name": "argocd",
				"name_with_namespace": "test argocd proton / argocd",
				"path": "argocd",
				"path_with_namespace": "test-argocd-proton/argocd",
				"created_at": "2021-06-01T17:30:44.724Z",
				"default_branch": "master",
				"tag_list": [
					"test-topic",
					"specific-topic"
				],
				"topics": [
					"test-topic",
					"specific-topic"
				],
				"ssh_url_to_repo": "git@gitlab.com:test-argocd-proton/argocd.git",
				"http_url_to_repo": "https://gitlab.com/test-argocd-proton/argocd.git",
				"web_url": "https://gitlab.com/test-argocd-proton/argocd",
				"readme_url": null,
				"avatar_url": null,
				"forks_count": 0,
				"star_count": 0,
				"last_activity_at": "2021-06-04T08:19:51.656Z",
				"namespace": {
					"id": 12258515,
					"name": "test argocd proton",
					"path": "test-argocd-proton",
					"kind": "gro* Connection #0 to host gitlab.com left intact up ",
					"full_path ": "test - argocd - proton ",
					"parent_id ": null,
					"avatar_url ": null,
					"web_url ": "https: //gitlab.com/groups/test-argocd-proton"
				},
				"container_registry_image_prefix": "registry.gitlab.com/test-argocd-proton/argocd",
				"_links": {
					"self": "https://gitlab.com/api/v4/projects/27084533",
					"issues": "https://gitlab.com/api/v4/projects/27084533/issues",
					"merge_requests": "https://gitlab.com/api/v4/projects/27084533/merge_requests",
					"repo_branches": "https://gitlab.com/api/v4/projects/27084533/repository/branches",
					"labels": "https://gitlab.com/api/v4/projects/27084533/labels",
					"events": "https://gitlab.com/api/v4/projects/27084533/events",
					"members": "https://gitlab.com/api/v4/projects/27084533/members",
					"cluster_agents": "https://gitlab.com/api/v4/projects/27084533/cluster_agents"
				},
				"packages_enabled": true,
				"empty_repo": false,
				"archived": false,
				"visibility": "public",
				"resolve_outdated_diff_discussions": false,
				"container_expiration_policy": {
					"cadence": "1d",
					"enabled": false,
					"keep_n": 10,
					"older_than": "90d",
					"name_regex": ".*",
					"name_regex_keep": null,
					"next_run_at": "2021-06-02T17:30:44.740Z"
				},
				"issues_enabled": true,
				"merge_requests_enabled": true,
				"wiki_enabled": true,
				"jobs_enabled": true,
				"snippets_enabled": true,
				"container_registry_enabled": true,
				"service_desk_enabled": true,
				"can_create_merge_request_in": false,
				"issues_access_level": "enabled",
				"repository_access_level": "enabled",
				"merge_requests_access_level": "enabled",
				"forking_access_level": "enabled",
				"wiki_access_level": "enabled",
				"builds_access_level": "enabled",
				"snippets_access_level": "enabled",
				"pages_access_level": "enabled",
				"operations_access_level": "enabled",
				"analytics_access_level": "enabled",
				"container_registry_access_level": "enabled",
				"security_and_compliance_access_level": "private",
				"emails_disabled": null,
				"shared_runners_enabled": true,
				"lfs_enabled": true,
				"creator_id": 2378866,
				"import_status": "none",
				"open_issues_count": 0,
				"ci_default_git_depth": 50,
				"ci_forward_deployment_enabled": true,
				"ci_job_token_scope_enabled": false,
				"public_jobs": true,
				"build_timeout": 3600,
				"auto_cancel_pending_pipelines": "enabled",
				"ci_config_path": "",
				"shared_with_groups": [],
				"only_allow_merge_if_pipeline_succeeds": false,
				"allow_merge_on_skipped_pipeline": null,
				"restrict_user_defined_variables": false,
				"request_access_enabled": true,
				"only_allow_merge_if_all_discussions_are_resolved": false,
				"remove_source_branch_after_merge": true,
				"printing_merge_request_link_enabled": true,
				"merge_method": "merge",
				"squash_option": "default_off",
				"suggestion_commit_message": null,
				"merge_commit_template": null,
				"squash_commit_template": null,
				"auto_devops_enabled": false,
				"auto_devops_deploy_strategy": "continuous",
				"autoclose_referenced_issues": true,
				"keep_latest_artifact": true,
				"runner_token_expiration_interval": null,
				"approvals_before_merge": 0,
				"mirror": false,
				"external_authorization_classification_label": "",
				"marked_for_deletion_at": null,
				"marked_for_deletion_on": null,
				"requirements_enabled": true,
				"requirements_access_level": "enabled",
				"security_and_compliance_enabled": false,
				"compliance_frameworks": [],
				"issues_template": null,
				"merge_requests_template": null,
				"merge_pipelines_enabled": false,
				"merge_trains_enabled": false
			}
			]`)
			if err != nil {
				t.Fail()
			}
		case "/api/v4/groups/test-argocd-proton/projects?include_subgroups=true&per_page=100&topic=&with_shared=true":
			_, err := io.WriteString(w, `[{
				"id": 27084533,
				"description": "",
				"name": "argocd",
				"name_with_namespace": "test argocd proton / argocd",
				"path": "argocd",
				"path_with_namespace": "test-argocd-proton/argocd",
				"created_at": "2021-06-01T17:30:44.724Z",
				"default_branch": "master",
				"tag_list": [
					"test-topic"
				],
				"topics": [
					"test-topic"
				],
				"ssh_url_to_repo": "git@gitlab.com:test-argocd-proton/argocd.git",
				"http_url_to_repo": "https://gitlab.com/test-argocd-proton/argocd.git",
				"web_url": "https://gitlab.com/test-argocd-proton/argocd",
				"readme_url": null,
				"avatar_url": null,
				"forks_count": 0,
				"star_count": 0,
				"last_activity_at": "2021-06-04T08:19:51.656Z",
				"namespace": {
					"id": 12258515,
					"name": "test argocd proton",
					"path": "test-argocd-proton",
					"kind": "gro* Connection #0 to host gitlab.com left intact up ",
					"full_path ": "test - argocd - proton ",
					"parent_id ": null,
					"avatar_url ": null,
					"web_url ": "https: //gitlab.com/groups/test-argocd-proton"
				},
				"container_registry_image_prefix": "registry.gitlab.com/test-argocd-proton/argocd",
				"_links": {
					"self": "https://gitlab.com/api/v4/projects/27084533",
					"issues": "https://gitlab.com/api/v4/projects/27084533/issues",
					"merge_requests": "https://gitlab.com/api/v4/projects/27084533/merge_requests",
					"repo_branches": "https://gitlab.com/api/v4/projects/27084533/repository/branches",
					"labels": "https://gitlab.com/api/v4/projects/27084533/labels",
					"events": "https://gitlab.com/api/v4/projects/27084533/events",
					"members": "https://gitlab.com/api/v4/projects/27084533/members",
					"cluster_agents": "https://gitlab.com/api/v4/projects/27084533/cluster_agents"
				},
				"packages_enabled": true,
				"empty_repo": false,
				"archived": false,
				"visibility": "public",
				"resolve_outdated_diff_discussions": false,
				"container_expiration_policy": {
					"cadence": "1d",
					"enabled": false,
					"keep_n": 10,
					"older_than": "90d",
					"name_regex": ".*",
					"name_regex_keep": null,
					"next_run_at": "2021-06-02T17:30:44.740Z"
				},
				"issues_enabled": true,
				"merge_requests_enabled": true,
				"wiki_enabled": true,
				"jobs_enabled": true,
				"snippets_enabled": true,
				"container_registry_enabled": true,
				"service_desk_enabled": true,
				"can_create_merge_request_in": false,
				"issues_access_level": "enabled",
				"repository_access_level": "enabled",
				"merge_requests_access_level": "enabled",
				"forking_access_level": "enabled",
				"wiki_access_level": "enabled",
				"builds_access_level": "enabled",
				"snippets_access_level": "enabled",
				"pages_access_level": "enabled",
				"operations_access_level": "enabled",
				"analytics_access_level": "enabled",
				"container_registry_access_level": "enabled",
				"security_and_compliance_access_level": "private",
				"emails_disabled": null,
				"shared_runners_enabled": true,
				"lfs_enabled": true,
				"creator_id": 2378866,
				"import_status": "none",
				"open_issues_count": 0,
				"ci_default_git_depth": 50,
				"ci_forward_deployment_enabled": true,
				"ci_job_token_scope_enabled": false,
				"public_jobs": true,
				"build_timeout": 3600,
				"auto_cancel_pending_pipelines": "enabled",
				"ci_config_path": "",
				"shared_with_groups": [],
				"only_allow_merge_if_pipeline_succeeds": false,
				"allow_merge_on_skipped_pipeline": null,
				"restrict_user_defined_variables": false,
				"request_access_enabled": true,
				"only_allow_merge_if_all_discussions_are_resolved": false,
				"remove_source_branch_after_merge": true,
				"printing_merge_request_link_enabled": true,
				"merge_method": "merge",
				"squash_option": "default_off",
				"suggestion_commit_message": null,
				"merge_commit_template": null,
				"squash_commit_template": null,
				"auto_devops_enabled": false,
				"auto_devops_deploy_strategy": "continuous",
				"autoclose_referenced_issues": true,
				"keep_latest_artifact": true,
				"runner_token_expiration_interval": null,
				"approvals_before_merge": 0,
				"mirror": false,
				"external_authorization_classification_label": "",
				"marked_for_deletion_at": null,
				"marked_for_deletion_on": null,
				"requirements_enabled": true,
				"requirements_access_level": "enabled",
				"security_and_compliance_enabled": false,
				"compliance_frameworks": [],
				"issues_template": null,
				"merge_requests_template": null,
				"merge_pipelines_enabled": false,
				"merge_trains_enabled": false
			},
			{
				"id": 27084534,
				"description": "This is a Shared Project",
				"name": "shared-argocd",
				"name_with_namespace": "shared project to test argocd proton / argocd",
				"path": "shared-argocd",
				"path_with_namespace": "test-shared-argocd-proton/shared-argocd",
				"created_at": "2021-06-11T17:30:44.724Z",
				"default_branch": "master",
				"tag_list": [
					"test-topic"
				],
				"topics": [
					"test-topic"
				],
				"ssh_url_to_repo": "git@gitlab.com:test-shared-argocd-proton/shared-argocd.git",
				"http_url_to_repo": "https://gitlab.com/test-shared-argocd-proton/shared-argocd.git",
				"web_url": "https://gitlab.com/test-shared-argocd-proton/shared-argocd",
				"readme_url": null,
				"avatar_url": null,
				"forks_count": 0,
				"star_count": 0,
				"last_activity_at": "2021-06-04T08:19:51.656Z",
				"namespace": {
					"id": 12258518,
					"name": "test shared argocd proton",
					"path": "test-shared-argocd-proton",
					"kind": "group",
					"full_path ": "test-shared-argocd-proton",
					"parent_id ": null,
					"avatar_url ": null,
					"web_url ": "https: //gitlab.com/groups/test-shared-argocd-proton"
				},
				"container_registry_image_prefix": "registry.gitlab.com/test-shared-argocd-proton/shared-argocd",
				"_links": {
					"self": "https://gitlab.com/api/v4/projects/27084534",
					"issues": "https://gitlab.com/api/v4/projects/27084534/issues",
					"merge_requests": "https://gitlab.com/api/v4/projects/27084534/merge_requests",
					"repo_branches": "https://gitlab.com/api/v4/projects/27084534/repository/branches",
					"labels": "https://gitlab.com/api/v4/projects/27084534/labels",
					"events": "https://gitlab.com/api/v4/projects/27084534/events",
					"members": "https://gitlab.com/api/v4/projects/27084534/members",
					"cluster_agents": "https://gitlab.com/api/v4/projects/27084534/cluster_agents"
				},
				"packages_enabled": true,
				"empty_repo": false,
				"archived": false,
				"visibility": "public",
				"resolve_outdated_diff_discussions": false,
				"container_expiration_policy": {
					"cadence": "1d",
					"enabled": false,
					"keep_n": 10,
					"older_than": "90d",
					"name_regex": ".*",
					"name_regex_keep": null,
					"next_run_at": "2021-06-12T17:30:44.740Z"
				},
				"issues_enabled": true,
				"merge_requests_enabled": true,
				"wiki_enabled": true,
				"jobs_enabled": true,
				"snippets_enabled": true,
				"container_registry_enabled": true,
				"service_desk_enabled": true,
				"can_create_merge_request_in": false,
				"issues_access_level": "enabled",
				"repository_access_level": "enabled",
				"merge_requests_access_level": "enabled",
				"forking_access_level": "enabled",
				"wiki_access_level": "enabled",
				"builds_access_level": "enabled",
				"snippets_access_level": "enabled",
				"pages_access_level": "enabled",
				"operations_access_level": "enabled",
				"analytics_access_level": "enabled",
				"container_registry_access_level": "enabled",
				"security_and_compliance_access_level": "private",
				"emails_disabled": null,
				"shared_runners_enabled": true,
				"lfs_enabled": true,
				"creator_id": 2378866,
				"import_status": "none",
				"open_issues_count": 0,
				"ci_default_git_depth": 50,
				"ci_forward_deployment_enabled": true,
				"ci_job_token_scope_enabled": false,
				"public_jobs": true,
				"build_timeout": 3600,
				"auto_cancel_pending_pipelines": "enabled",
				"ci_config_path": "",
				"shared_with_groups": [
					{
						"group_id": 12258515,
						"group_name": "test-argocd-proton",
						"group_full_path": "test-shared-argocd-proton",
						"group_access_level": 30,
						"expires_at": null
					}
				],
				"only_allow_merge_if_pipeline_succeeds": false,
				"allow_merge_on_skipped_pipeline": null,
				"restrict_user_defined_variables": false,
				"request_access_enabled": true,
				"only_allow_merge_if_all_discussions_are_resolved": false,
				"remove_source_branch_after_merge": true,
				"printing_merge_request_link_enabled": true,
				"merge_method": "merge",
				"squash_option": "default_off",
				"suggestion_commit_message": null,
				"merge_commit_template": null,
				"squash_commit_template": null,
				"auto_devops_enabled": false,
				"auto_devops_deploy_strategy": "continuous",
				"autoclose_referenced_issues": true,
				"keep_latest_artifact": true,
				"runner_token_expiration_interval": null,
				"approvals_before_merge": 0,
				"mirror": false,
				"external_authorization_classification_label": "",
				"marked_for_deletion_at": null,
				"marked_for_deletion_on": null,
				"requirements_enabled": true,
				"requirements_access_level": "enabled",
				"security_and_compliance_enabled": false,
				"compliance_frameworks": [],
				"issues_template": null,
				"merge_requests_template": null,
				"merge_pipelines_enabled": false,
				"merge_trains_enabled": false
			}]`)
			if err != nil {
				t.Fail()
			}
		case "/api/v4/projects/27084533/repository/branches/master":
			_, err := io.WriteString(w, `{
				"name": "master",
				"commit": {
					"id": "8898d7999fc99dd0fd578650b58b244fc63f6b53",
					"short_id": "8898d799",
					"created_at": "2021-06-04T08:24:44.000+00:00",
					"parent_ids": ["3c9d50be1ef949ad28674e238c7e12a17b1e9706", "56482e001731640b4123cf177e51c696f08a3005"],
					"title": "Merge branch 'pipeline-1317911429' into 'master'",
					"message": "Merge branch 'pipeline-1317911429' into 'master'\n\n[testapp-ci] manifests/demo/test-app.yaml: release v1.1.0\n\nSee merge request test-argocd-proton/argocd!3",
					"author_name": "Martin Vozník",
					"author_email": "martin@voznik.cz",
					"authored_date": "2021-06-04T08:24:44.000+00:00",
					"committer_name": "Martin Vozník",
					"committer_email": "martin@voznik.cz",
					"committed_date": "2021-06-04T08:24:44.000+00:00",
					"trailers": {},
					"web_url": "https://gitlab.com/test-argocd-proton/argocd/-/commit/8898d7999fc99dd0fd578650b58b244fc63f6b53"
				},
				"merged": false,
				"protected": true,
				"developers_can_push": false,
				"developers_can_merge": false,
				"can_push": false,
				"default": true,
				"web_url": "https://gitlab.com/test-argocd-proton/argocd/-/tree/master"
			}`)
			if err != nil {
				t.Fail()
			}
		case "/api/v4/projects/56522142/repository/branches/master":
			_, err := io.WriteString(w, `{
				"name": "master",
				"commit": {
					"id": "9998d7999fc99dd0fd578650b58b244fc63f6b53",
					"short_id": "9998d799",
					"created_at": "2023-08-04T08:14:14.000+00:00",
					"parent_ids": ["5d9d50be1ef949ad28674e238c7e12a17b1e9706", "99482e001731640b4123cf177e51c696f08a3005"],
					"title": "Merge branch 'pipeline-4547911429' into 'master'",
					"message": "Merge branch 'pipeline-4547911429' into 'master'\n\n[testapp-ci] manifests/demo/test-app.yaml: release v1.2.0\n\nSee merge request test-argocd-proton/argocd!3",
					"author_name": "Martin Vozník",
					"author_email": "martin@voznik.cz",
					"authored_date": "2023-08-04T08:14:14.000+00:00",
					"committer_name": "Martin Vozník",
					"committer_email": "martin@voznik.cz",
					"committed_date": "2023-08-04T08:14:14.000+00:00",
					"trailers": {},
					"web_url": "https://gitlab.com/test-argocd-proton/argocd/-/commit/9998d7999fc99dd0fd578650b58b244fc63f6b53"
				},
				"merged": false,
				"protected": true,
				"developers_can_push": false,
				"developers_can_merge": false,
				"can_push": false,
				"default": true,
				"web_url": "https://gitlab.com/test-argocd-proton/argocd/-/tree/master"
			}`)
			if err != nil {
				t.Fail()
			}
		case "/api/v4/projects/27084533/repository/branches?per_page=100":
			_, err := io.WriteString(w, `[{
				"name": "master",
				"commit": {
					"id": "8898d7999fc99dd0fd578650b58b244fc63f6b53",
					"short_id": "8898d799",
					"created_at": "2021-06-04T08:24:44.000+00:00",
					"parent_ids": null,
					"title": "Merge branch 'pipeline-1317911429' into 'master'",
					"message": "Merge branch 'pipeline-1317911429' into 'master'",
					"author_name": "Martin Vozník",
					"author_email": "martin@voznik.cz",
					"authored_date": "2021-06-04T08:24:44.000+00:00",
					"committer_name": "Martin Vozník",
					"committer_email": "martin@voznik.cz",
					"committed_date": "2021-06-04T08:24:44.000+00:00",
					"trailers": null,
					"web_url": "https://gitlab.com/test-argocd-proton/argocd/-/commit/8898d7999fc99dd0fd578650b58b244fc63f6b53"
				},
				"merged": false,
				"protected": true,
				"developers_can_push": false,
				"developers_can_merge": false,
				"can_push": false,
				"default": true,
				"web_url": "https://gitlab.com/test-argocd-proton/argocd/-/tree/master"
			}, {
				"name": "pipeline-1310077506",
				"commit": {
					"id": "0f92540e5f396ba960adea4ed0aa905baf3f73d1",
					"short_id": "0f92540e",
					"created_at": "2021-06-01T18:39:59.000+00:00",
					"parent_ids": null,
					"title": "[testapp-ci] manifests/demo/test-app.yaml: release v1.0.1",
					"message": "[testapp-ci] manifests/demo/test-app.yaml: release v1.0.1",
					"author_name": "ci-test-app",
					"author_email": "mvoznik+cicd@protonmail.com",
					"authored_date": "2021-06-01T18:39:59.000+00:00",
					"committer_name": "ci-test-app",
					"committer_email": "mvoznik+cicd@protonmail.com",
					"committed_date": "2021-06-01T18:39:59.000+00:00",
					"trailers": null,
					"web_url": "https://gitlab.com/test-argocd-proton/argocd/-/commit/0f92540e5f396ba960adea4ed0aa905baf3f73d1"
				},
				"merged": false,
				"protected": false,
				"developers_can_push": false,
				"developers_can_merge": false,
				"can_push": false,
				"default": false,
				"web_url": "https://gitlab.com/test-argocd-proton/argocd/-/tree/pipeline-1310077506"
			}]`)
			if err != nil {
				t.Fail()
			}
		case "/api/v4/projects/27084534/repository/branches?per_page=100":
			_, err := io.WriteString(w, `[{
				"name": "master",
				"commit": {
					"id": "8898d7999fc99dd0fd578650b58b244fc63f6b53",
					"short_id": "8898d799",
					"created_at": "2021-06-04T08:24:44.000+00:00",
					"parent_ids": null,
					"title": "Merge branch 'pipeline-1317911429' into 'master'",
					"message": "Merge branch 'pipeline-1317911429' into 'master'",
					"author_name": "Martin Vozník",
					"author_email": "martin@voznik.cz",
					"authored_date": "2021-06-04T08:24:44.000+00:00",
					"committer_name": "Martin Vozník",
					"committer_email": "martin@voznik.cz",
					"committed_date": "2021-06-04T08:24:44.000+00:00",
					"trailers": null,
					"web_url": "https://gitlab.com/test-shared-argocd-proton/shared-argocd/-/commit/8898d7999fc99dd0fd578650b58b244fc63f6b53"
				},
				"merged": false,
				"protected": true,
				"developers_can_push": false,
				"developers_can_merge": false,
				"can_push": false,
				"default": true,
				"web_url": "https://gitlab.com/test-shared-argocd-proton/shared-argocd/-/tree/master"
			}, {
				"name": "pipeline-2310077506",
				"commit": {
					"id": "0f92540e5f396ba960adea4ed0aa905baf3f73d1",
					"short_id": "0f92540e",
					"created_at": "2021-06-01T18:39:59.000+00:00",
					"parent_ids": null,
					"title": "[testapp-ci] manifests/demo/test-app.yaml: release v1.0.1",
					"message": "[testapp-ci] manifests/demo/test-app.yaml: release v1.0.1",
					"author_name": "ci-test-app",
					"author_email": "mvoznik+cicd@protonmail.com",
					"authored_date": "2021-06-01T18:39:59.000+00:00",
					"committer_name": "ci-test-app",
					"committer_email": "mvoznik+cicd@protonmail.com",
					"committed_date": "2021-06-01T18:39:59.000+00:00",
					"trailers": null,
					"web_url": "https://gitlab.com/test-shared-argocd-proton/shared-argocd/-/commit/0f92540e5f396ba960adea4ed0aa905baf3f73d1"
				},
				"merged": false,
				"protected": false,
				"developers_can_push": false,
				"developers_can_merge": false,
				"can_push": false,
				"default": false,
				"web_url": "https://gitlab.com/test-shared-argocd-proton/shared-argocd/-/tree/pipeline-1310077506"
			}]`)
			if err != nil {
				t.Fail()
			}
		case "/api/v4/projects/27084538/repository/branches?per_page=100":
			_, err := io.WriteString(w, `[{
				"name": "master",
				"commit": {
					"id": "8898d7999fc99dd0fd578650b58b244fc63f6b58",
					"short_id": "8898d801",
					"created_at": "2021-06-04T08:24:44.000+00:00",
					"parent_ids": null,
					"title": "Merge branch 'pipeline-1317911429' into 'master'",
					"message": "Merge branch 'pipeline-1317911429' into 'master'",
					"author_name": "Martin Vozník",
					"author_email": "martin@voznik.cz",
					"authored_date": "2021-06-04T08:24:44.000+00:00",
					"committer_name": "Martin Vozník",
					"committer_email": "martin@voznik.cz",
					"committed_date": "2021-06-04T08:24:44.000+00:00",
					"trailers": null,
					"web_url": "https://gitlab.com/test-argocd-proton/subgroup/argocd-subgroup/-/commit/8898d7999fc99dd0fd578650b58b244fc63f6b53"
				},
				"merged": false,
				"protected": true,
				"developers_can_push": false,
				"developers_can_merge": false,
				"can_push": false,
				"default": true,
				"web_url": "https://gitlab.com/test-argocd-proton/subgroup/argocd-subgroup/-/tree/master"
			}, {
				"name": "pipeline-2310077506",
				"commit": {
					"id": "0f92540e5f396ba960adea4ed0aa905baf3f73d1",
					"short_id": "0f92540e",
					"created_at": "2021-06-01T18:39:59.000+00:00",
					"parent_ids": null,
					"title": "[testapp-ci] manifests/demo/test-app.yaml: release v1.0.1",
					"message": "[testapp-ci] manifests/demo/test-app.yaml: release v1.0.1",
					"author_name": "ci-test-app",
					"author_email": "mvoznik+cicd@protonmail.com",
					"authored_date": "2021-06-01T18:39:59.000+00:00",
					"committer_name": "ci-test-app",
					"committer_email": "mvoznik+cicd@protonmail.com",
					"committed_date": "2021-06-01T18:39:59.000+00:00",
					"trailers": null,
					"web_url": "https://gitlab.com/test-argocd-proton/subgroup/argocd-subgroup/-/commit/0f92540e5f396ba960adea4ed0aa905baf3f73d1"
				},
				"merged": false,
				"protected": false,
				"developers_can_push": false,
				"developers_can_merge": false,
				"can_push": false,
				"default": false,
				"web_url": "https://gitlab.com/test-argocd-proton/subgroup/argocd-subgroup/-/tree/pipeline-1310077506"
			}]`)
			if err != nil {
				t.Fail()
			}
		case "/api/v4/projects/56522142/repository/branches?per_page=100":
			_, err := io.WriteString(w, `[{
				"name": "master",
				"commit": {
					"id": "8898d8889fc99dd0fd578650b58b244fc63f6b58",
					"short_id": "8898d801",
					"created_at": "2021-06-04T08:24:44.000+00:00",
					"parent_ids": null,
					"title": "Merge branch 'pipeline-1317911429' into 'master'",
					"message": "Merge branch 'pipeline-1317911429' into 'master'",
					"author_name": "Martin Vozník",
					"author_email": "martin@voznik.cz",
					"authored_date": "2021-06-04T08:24:44.000+00:00",
					"committer_name": "Martin Vozník",
					"committer_email": "martin@voznik.cz",
					"committed_date": "2021-06-04T08:24:44.000+00:00",
					"trailers": null,
					"web_url": "https://gitlab.com/test-argocd-proton/subgroup/argocd-subgroup/-/commit/8898d7999fc99dd0fd578650b58b244fc63f6b53"
				},
				"merged": false,
				"protected": true,
				"developers_can_push": false,
				"developers_can_merge": false,
				"can_push": false,
				"default": true,
				"web_url": "https://gitlab.com/test-argocd-proton/subgroup/argocd-subgroup/-/tree/master"
			}, {
				"name": "pipeline-2310077506",
				"commit": {
					"id": "0f92540e5f396ba960adea4ed0aa905baf3f73d1",
					"short_id": "0f92540e",
					"created_at": "2021-06-01T18:39:59.000+00:00",
					"parent_ids": null,
					"title": "[testapp-ci] manifests/demo/test-app.yaml: release v1.0.1",
					"message": "[testapp-ci] manifests/demo/test-app.yaml: release v1.0.1",
					"author_name": "ci-test-app",
					"author_email": "mvoznik+cicd@protonmail.com",
					"authored_date": "2021-06-01T18:39:59.000+00:00",
					"committer_name": "ci-test-app",
					"committer_email": "mvoznik+cicd@protonmail.com",
					"committed_date": "2021-06-01T18:39:59.000+00:00",
					"trailers": null,
					"web_url": "https://gitlab.com/test-argocd-proton/subgroup/argocd-subgroup/-/commit/0f92540e5f396ba960adea4ed0aa905baf3f73d1"
				},
				"merged": false,
				"protected": false,
				"developers_can_push": false,
				"developers_can_merge": false,
				"can_push": false,
				"default": false,
				"web_url": "https://gitlab.com/test-argocd-proton/subgroup/argocd-subgroup/-/tree/pipeline-1310077506"
			}]`)
			if err != nil {
				t.Fail()
			}
		case "/api/v4/projects/test-argocd-proton%2Fargocd":
			_, err := io.WriteString(w, `{
				"id": 27084533,
				"description": "",
				"name": "argocd",
				"name_with_namespace": "test argocd proton / argocd",
				"path": "argocd",
				"path_with_namespace": "test-argocd-proton/argocd",
				"created_at": "2021-06-01T17:30:44.724Z",
				"default_branch": "master",
				"tag_list": [
					"test-topic"
				],
				"topics": [
					"test-topic"
				],
				"ssh_url_to_repo": "git@gitlab.com:test-argocd-proton/argocd.git",
				"http_url_to_repo": "https://gitlab.com/test-argocd-proton/argocd.git",
				"web_url": "https://gitlab.com/test-argocd-proton/argocd",
				"readme_url": null,
				"avatar_url": null,
				"forks_count": 0,
				"star_count": 0,
				"last_activity_at": "2021-06-04T08:19:51.656Z",
				"namespace": {
					"id": 12258515,
					"name": "test argocd proton",
					"path": "test-argocd-proton",
					"kind": "group",
					"full_path": "test-argocd-proton",
					"parent_id": null,
					"avatar_url": null,
					"web_url": "https://gitlab.com/groups/test-argocd-proton"
				}
			}`)
			if err != nil {
				t.Fail()
			}
		case "/api/v4/projects/27084533/repository/tree?path=argocd&ref=master",
			"/api/v4/projects/27084533/repository/tree?path=argocd&per_page=100&ref=master":
			_, err := io.WriteString(w, `[{"id":"ca14f2a3718159c74572a5325fb4bfb0662a2d3e","name":"ingress.yaml","type":"blob","path":"argocd/ingress.yaml","mode":"100644"},{"id":"de2a53a73b1550b3e0f4d37ea0a6d878bf9c5096","name":"install.yaml","type":"blob","path":"argocd/install.yaml","mode":"100644"}]`)
			if err != nil {
				t.Fail()
			}
		case "/api/v4/projects/27084533/repository/tree?path=.&ref=master",
			"/api/v4/projects/27084533/repository/tree?per_page=100&ref=master":
			_, err := io.WriteString(w, `[{"id":"f2bf99fa8f7a27df9c43d2dffc8c8cd747f3181a","name":"argocd","type":"tree","path":"argocd","mode":"040000"},{"id":"68a3125232e01c1583a6a6299534ce10c5e7dd83","name":"manifests","type":"tree","path":"manifests","mode":"040000"}]`)
			if err != nil {
				t.Fail()
			}
			// Recent versions of the Gitlab API (v17.7+) listTree return 404 not only when a file doesn't exist, but also
			// when a path is to a file instead of a directory. Code was refactored to explicitly search for file then
			// search for directory, catching 404 errors as "file not found".
		case "/api/v4/projects/27084533/repository/files/argocd?ref=master",
			"/api/v4/projects/27084533/repository/files/notathing?ref=master",
			"/api/v4/projects/27084533/repository/tree?path=notathing&ref=master",
			"/api/v4/projects/27084533/repository/files/argocd%2Fnotathing%2Eyaml?ref=master",
			"/api/v4/projects/27084533/repository/tree?path=argocd%2Fnotathing.yaml&ref=master",
			"/api/v4/projects/27084533/repository/files/notathing%2Fnotathing%2Eyaml?ref=master",
			"/api/v4/projects/27084533/repository/tree?path=notathing%2Fnotathing.yaml&ref=master",
			"/api/v4/projects/27084533/repository/files/notathing%2Fnotathing%2Fnotathing%2Eyaml?ref=master",
			"/api/v4/projects/27084533/repository/tree?path=notathing%2Fnotathing%2Fnotathing.yaml&ref=master",
			"/api/v4/projects/27084533/repository/branches/foo":
			w.WriteHeader(http.StatusNotFound)
		case "/api/v4/projects/27084533/repository/files/argocd%2Finstall%2Eyaml?ref=master":
			_, err := io.WriteString(w, `{"file_name":"install.yaml","file_path":"argocd/install.yaml","size":0,"encoding":"base64","content_sha256":"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855","ref":"main","blob_id":"e69de29bb2d1d6434b8b29ae775ad8c2e48c5391","commit_id":"6d4c0f9d34534ccc73aa3f3180b25e2aebe630eb","last_commit_id":"b50eb63f9c0e09bfdb070db26fd32c7210291f52","execute_filemode":false,"content":""}`)
			if err != nil {
				t.Fail()
			}
		default:
			_, err := io.WriteString(w, `[]`)
			if err != nil {
				t.Fail()
			}
		}
	}
}

func TestGitlabListRepos(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, proto, topic                                                                             string
		hasError, allBranches, includeSubgroups, includeSharedProjects, includeArchivedRepos, insecure bool
		branches                                                                                       []string
		expectedRepos                                                                                  []*Repository
		filters                                                                                        []v1alpha1.SCMProviderGeneratorFilter
	}{
		{
			name:                 "blank protocol",
			allBranches:          false,
			includeArchivedRepos: false,
			filters:              []v1alpha1.SCMProviderGeneratorFilter{},

			branches: []string{"master"},
			expectedRepos: []*Repository{
				{
					Organization: "",
					Repository:   "argocd",
					Branch:       "master",
					URL:          "git@gitlab.com:test-argocd-proton/argocd.git",
					SHA:          "8898d7999fc99dd0fd578650b58b244fc63f6b53",
					RepositoryId: int64(27084533),
					Labels:       []string{"test-topic"},
				},
			},
		},
		{
			name:                 "ssh protocol",
			proto:                "ssh",
			allBranches:          false,
			includeArchivedRepos: false,
			filters:              []v1alpha1.SCMProviderGeneratorFilter{},

			branches: []string{"master"},
			expectedRepos: []*Repository{
				{
					Organization: "",
					Repository:   "argocd",
					Branch:       "master",
					URL:          "git@gitlab.com:test-argocd-proton/argocd.git",
					SHA:          "8898d7999fc99dd0fd578650b58b244fc63f6b53",
					RepositoryId: int64(27084533),
					Labels:       []string{"test-topic"},
				},
			},
		},
		{
			name:                 "https protocol",
			proto:                "https",
			allBranches:          false,
			includeArchivedRepos: false,
			filters:              []v1alpha1.SCMProviderGeneratorFilter{},

			branches: []string{"master"},
			expectedRepos: []*Repository{
				{
					Organization: "",
					Repository:   "argocd",
					Branch:       "master",
					URL:          "https://gitlab.com/test-argocd-proton/argocd.git",
					SHA:          "8898d7999fc99dd0fd578650b58b244fc63f6b53",
					RepositoryId: int64(27084533),
					Labels:       []string{"test-topic"},
				},
			},
		},
		{
			name:                 "labelmatch",
			proto:                "ssh",
			allBranches:          false,
			includeArchivedRepos: false,
			filters: []v1alpha1.SCMProviderGeneratorFilter{
				{
					LabelMatch: new("test-topic"),
				},
			},

			branches: []string{"master"},
			expectedRepos: []*Repository{
				{
					Organization: "",
					Repository:   "argocd",
					Branch:       "master",
					URL:          "git@gitlab.com:test-argocd-proton/argocd.git",
					SHA:          "8898d7999fc99dd0fd578650b58b244fc63f6b53",
					RepositoryId: int64(27084533),
					Labels:       []string{"test-topic"},
				},
			},
		},
		{
			name:     "other protocol",
			proto:    "other",
			hasError: true,
		},
		{
			name:                 "all branches",
			allBranches:          true,
			includeArchivedRepos: false,
			filters:              []v1alpha1.SCMProviderGeneratorFilter{},

			branches: []string{"master"},
			expectedRepos: []*Repository{
				{
					Organization: "",
					Repository:   "argocd",
					Branch:       "master",
					URL:          "git@gitlab.com:test-argocd-proton/argocd.git",
					SHA:          "8898d7999fc99dd0fd578650b58b244fc63f6b53",
					RepositoryId: int64(27084533),
					Labels:       []string{"test-topic"},
				},
			},
		},
		{
			name:                  "all subgroups",
			allBranches:           true,
			branches:              []string{"master"},
			includeSharedProjects: false,
			includeSubgroups:      true,
			includeArchivedRepos:  false,
			filters:               []v1alpha1.SCMProviderGeneratorFilter{},

			expectedRepos: []*Repository{
				{
					Organization: "",
					Repository:   "argocd",
					Branch:       "master",
					URL:          "git@gitlab.com:test-argocd-proton/argocd.git",
					SHA:          "8898d7999fc99dd0fd578650b58b244fc63f6b53",
					RepositoryId: int64(27084533),
					Labels:       []string{"test-topic", "specific-topic"},
				},
				{
					Organization: "",
					Repository:   "argocd-subgroup",
					Branch:       "master",
					URL:          "git@gitlab.com:test-argocd-proton/subgroup/argocd-subgroup.git",
					SHA:          "8898d7999fc99dd0fd578650b58b244fc63f6b58",
					RepositoryId: int64(27084538),
					Labels:       []string{"test-topic"},
				},
			},
		},
		{
			name:                  "all subgroups and shared projects",
			allBranches:           true,
			branches:              []string{"master"},
			includeSharedProjects: true,
			includeSubgroups:      true,
			includeArchivedRepos:  false,
			filters:               []v1alpha1.SCMProviderGeneratorFilter{},

			expectedRepos: []*Repository{
				{
					Organization: "",
					Repository:   "argocd",
					Branch:       "master",
					URL:          "git@gitlab.com:test-argocd-proton/argocd.git",
					SHA:          "8898d7999fc99dd0fd578650b58b244fc63f6b53",
					RepositoryId: int64(27084533),
					Labels:       []string{"test-topic"},
				},
				{
					Organization: "",
					Repository:   "shared-argocd",
					Branch:       "master",
					URL:          "git@gitlab.com:test-shared-argocd-proton/shared-argocd.git",
					SHA:          "8898d7999fc99dd0fd578650b58b244fc63f6b53",
					RepositoryId: int64(27084534),
					Labels:       []string{"test-topic"},
				},
			},
		},
		{
			name:                 "specific topic",
			allBranches:          true,
			branches:             []string{"master"},
			includeSubgroups:     false,
			topic:                "specific-topic",
			includeArchivedRepos: false,
			filters:              []v1alpha1.SCMProviderGeneratorFilter{},

			expectedRepos: []*Repository{
				{
					Organization: "",
					Repository:   "argocd",
					Branch:       "master",
					URL:          "git@gitlab.com:test-argocd-proton/argocd.git",
					SHA:          "8898d7999fc99dd0fd578650b58b244fc63f6b53",
					RepositoryId: int64(27084533),
					Labels:       []string{"test-topic", "specific-topic"},
				},
			},
		},
		{
			name:                 "all branches with archived repos",
			allBranches:          true,
			branches:             []string{"master"},
			includeSubgroups:     false,
			includeArchivedRepos: true,
			filters:              []v1alpha1.SCMProviderGeneratorFilter{},

			expectedRepos: []*Repository{
				{
					Organization: "",
					Repository:   "argocd",
					Branch:       "master",
					URL:          "git@gitlab.com:test-argocd-proton/argocd.git",
					SHA:          "8898d7999fc99dd0fd578650b58b244fc63f6b53",
					RepositoryId: int64(27084533),
					Labels:       []string{},
				},
				{
					Organization: "",
					Repository:   "another-repo",
					Branch:       "master",
					URL:          "git@gitlab.com:test-argocd-proton/another-repo.git",
					SHA:          "8898d8889fc99dd0fd578650b58b244fc63f6b58",
					RepositoryId: int64(56522142),
					Labels:       []string{"test-topic"},
				},
			},
		},
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gitlabMockHandler(t)(w, r)
	}))
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			provider, _ := NewGitlabProvider("test-argocd-proton", "", ts.URL, c.allBranches, c.includeSubgroups, c.includeSharedProjects, c.includeArchivedRepos, c.insecure, "", c.topic, nil, "", "")
			rawRepos, err := ListRepos(t.Context(), provider, c.filters, c.proto)
			if c.hasError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)

				repos := []*Repository{}
				uniqueRepos := map[string]int{}

				for _, r := range rawRepos {
					if _, ok := uniqueRepos[r.Repository]; !ok {
						repos = append(repos, r)
					}
					uniqueRepos[r.Repository]++
				}
				assert.NotEmpty(t, repos)

				// In case of listing subgroups, validate the number of returned projects
				if c.includeSubgroups || c.includeSharedProjects {
					assert.Len(t, uniqueRepos, 2)
				}
				// In case we filter on the topic, ensure we got only one repo returned
				if c.topic != "" {
					assert.Len(t, uniqueRepos, 1)
				}
				assert.Len(t, repos, len(c.expectedRepos))
				assert.ElementsMatch(t, c.expectedRepos, repos)
			}
		})
	}
}

func TestGitlabListReposSkipsDisabledRepository(t *testing.T) {
	t.Parallel()

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var body string
		switch r.URL.Path {
		case "/api/v4/groups/group/projects":
			body = `[
				{"id":1,"path":"disabled","namespace":{"full_path":"group"},"repository_access_level":"disabled"},
				{"id":2,"path":"private","namespace":{"full_path":"group"},"repository_access_level":"private"},
				{"id":3,"path":"unspecified","namespace":{"full_path":"group"}},
				{"id":4,"path":"unreadable","namespace":{"full_path":"group"},"repository_access_level":"private"}
			]`
		case "/api/v4/projects/2/repository/branches", "/api/v4/projects/3/repository/branches":
			body = `[{"name":"main","default":true,"commit":{"id":"abc"}}]`
		case "/api/v4/projects/1/repository/branches":
			t.Error("disabled repository should not be queried for branches")
			http.NotFound(w, r)
			return
		default:
			http.NotFound(w, r)
			return
		}
		_, err := io.WriteString(w, body)
		assert.NoError(t, err)
	}))
	t.Cleanup(ts.Close)

	provider, err := NewGitlabProvider("group", "test-token", ts.URL, true, false, false, false, false, "", "", nil, "", "")
	require.NoError(t, err)
	repos, err := ListRepos(t.Context(), provider, nil, "")
	require.NoError(t, err)
	require.Len(t, repos, 2)
	assert.Equal(t, "private", repos[0].Repository)
	assert.Equal(t, "unspecified", repos[1].Repository)
}

func TestGitlabHasPath(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gitlabMockHandler(t)(w, r)
	}))
	host, _ := NewGitlabProvider("test-argocd-proton", "", ts.URL, false, true, true, false, false, "", "", nil, "", "")
	repo := &Repository{
		Organization: "test-argocd-proton",
		Repository:   "argocd",
		Branch:       "master",
	}

	cases := []struct {
		name, path string
		exists     bool
	}{
		{
			name:   "directory exists",
			path:   "argocd",
			exists: true,
		},
		{
			name:   "file exists",
			path:   "argocd/install.yaml",
			exists: true,
		},
		{
			name:   "directory does not exist",
			path:   "notathing",
			exists: false,
		},
		{
			name:   "file does not exist",
			path:   "argocd/notathing.yaml",
			exists: false,
		},
		{
			name:   "noexistent file in noexistent directory",
			path:   "notathing/notathing.yaml",
			exists: false,
		},
		{
			name:   "noexistent file in nested noexistent directory",
			path:   "notathing/notathing/notathing.yaml",
			exists: false,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ok, err := host.RepoHasPath(t.Context(), repo, c.path)
			require.NoError(t, err)
			assert.Equal(t, c.exists, ok)
		})
	}
}

func TestGitlabRepoHasPathLookups(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name             string
		path             string
		sha              string
		trees            map[string]string
		fileStatus       int
		directTreeStatus int
		wantFilePath     string
		exists           bool
		wantErr          bool
	}{
		{
			name:       "file lookup returns 403",
			path:       "app/deploy.yaml",
			fileStatus: http.StatusForbidden,
			wantErr:    true,
		},
		{
			name:             "direct tree lookup returns 403",
			path:             "app/charts",
			directTreeStatus: http.StatusForbidden,
			wantErr:          true,
		},
		{
			name:         "leading slash is removed",
			path:         "/argocd",
			wantFilePath: "argocd",
			trees:        map[string]string{"argocd:": `[{"name":"Chart.yaml","type":"blob"}]`},
			exists:       true,
		},
		{
			name:         "repeated slash is collapsed",
			path:         "a//b",
			wantFilePath: "a/b",
			trees:        map[string]string{"a/b:": `[{"name":"Chart.yaml","type":"blob"}]`},
			exists:       true,
		},
		{
			name:   "empty path checks the repository root",
			trees:  map[string]string{":": `[]`},
			exists: true,
		},
		{
			name:   "directory found by the direct tree lookup",
			path:   "app/charts",
			trees:  map[string]string{"app/charts:": `[{"name":"Chart.yaml","type":"blob"}]`},
			exists: true,
		},
		{
			name: "empty direct listing does not prove a path exists",
			path: "app/deploy.yaml",
			trees: map[string]string{
				"app/deploy.yaml:": `[]`,
				"app:":             `[{"name":"README.md","type":"blob"}]`,
			},
		},
		{
			name:  "missing path in a readable parent",
			path:  "app/deploy.yaml",
			trees: map[string]string{"app:": `[{"name":"README.md","type":"blob"}]`},
		},
		{
			name:   "file listing contradicts a file endpoint 404",
			path:   "app/deploy.yaml",
			trees:  map[string]string{"app:": `[{"name":"deploy.yaml","type":"blob"}]`},
			exists: true,
		},
		{
			name: "directory on the second page at the discovered commit",
			path: "app/charts",
			sha:  "8898d7999fc99dd0fd578650b58b244fc63f6b53",
			trees: map[string]string{
				"app:":  `[{"name":"README.md","type":"blob"}]`,
				"app:2": `[{"name":"charts","type":"tree"}]`,
			},
			exists: true,
		},
		{
			name:  "missing ancestor confirmed by root listing",
			path:  "absent/parent/deploy.yaml",
			trees: map[string]string{":": `[{"name":"app","type":"tree"}]`},
		},
		{
			name:  "ancestor is a file",
			path:  "app/deploy.yaml",
			trees: map[string]string{":": `[{"name":"app","type":"blob"}]`},
		},
		{
			name:    "existing parent cannot be read",
			path:    "app/deploy.yaml",
			trees:   map[string]string{":": `[{"name":"app","type":"tree"}]`},
			wantErr: true,
		},
		{
			name:    "root listing returns 404",
			path:    "app/deploy.yaml",
			wantErr: true,
		},
		{
			name:    "second page returns 404",
			path:    "app/deploy.yaml",
			trees:   map[string]string{"app:": `[{"name":"README.md","type":"blob"}]`, "app:2": ""},
			wantErr: true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ref := "main"
			if c.sha != "" {
				ref = c.sha
			}
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v4/projects/group/repo":
					_, err := io.WriteString(w, `{"id":1}`)
					assert.NoError(t, err)
				case "/api/v4/projects/1/repository/tree":
					assert.NotEqual(t, http.StatusForbidden, c.fileStatus, "should stop after a forbidden file lookup")
					query := r.URL.Query()
					assert.Equal(t, ref, query.Get("ref"))
					parent, page := query.Get("path"), query.Get("page")
					if c.path == "" {
						assert.NotContains(t, query, "path")
					}
					if c.directTreeStatus != 0 {
						assert.Equal(t, c.path, parent, "should only query the exact path")
						w.WriteHeader(c.directTreeStatus)
						return
					}
					body := c.trees[parent+":"+page]
					if body == "" {
						http.NotFound(w, r)
						return
					}
					if _, hasSecondPage := c.trees[parent+":2"]; page == "" && hasSecondPage {
						w.Header().Set("Link", `<?page=2>; rel="next"`)
					}
					_, err := io.WriteString(w, body)
					assert.NoError(t, err)
				default:
					const filePrefix = "/api/v4/projects/1/repository/files/"
					assert.NotEmpty(t, c.path, "should skip the file lookup for the repository root")
					assert.True(t, strings.HasPrefix(r.URL.Path, filePrefix), "unexpected request path %q", r.URL.Path)
					assert.Equal(t, ref, r.URL.Query().Get("ref"))
					if c.wantFilePath != "" {
						assert.Equal(t, filePrefix+c.wantFilePath, r.URL.Path)
					}
					if c.fileStatus != 0 {
						w.WriteHeader(c.fileStatus)
						return
					}
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(ts.Close)

			provider, err := NewGitlabProvider("group", "test-token", ts.URL, false, false, false, false, false, "", "", nil, "", "")
			require.NoError(t, err)
			exists, err := provider.RepoHasPath(t.Context(), &Repository{Organization: "group", Repository: "repo", Branch: "main", SHA: c.sha}, c.path)
			if c.wantErr {
				require.Error(t, err)
				if c.fileStatus == http.StatusForbidden || c.directTreeStatus == http.StatusForbidden {
					var response *gitlab.ErrorResponse
					require.ErrorAs(t, err, &response)
					assert.True(t, response.HasStatusCode(http.StatusForbidden), "expected forbidden response, got %v", err)
				}
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, c.exists, exists)
		})
	}
}

func TestGitlabGetBranches(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gitlabMockHandler(t)(w, r)
	}))
	host, _ := NewGitlabProvider("test-argocd-proton", "", ts.URL, false, true, true, false, false, "", "", nil, "", "")

	repo := &Repository{
		RepositoryId: int64(27084533),
		Branch:       "master",
	}
	t.Run("branch exists", func(t *testing.T) {
		t.Parallel()
		repos, err := host.GetBranches(t.Context(), repo)
		require.NoError(t, err)
		assert.Equal(t, "master", repos[0].Branch)
	})

	repo2 := &Repository{
		RepositoryId: int64(27084533),
		Branch:       "foo",
	}
	t.Run("unknown branch", func(t *testing.T) {
		t.Parallel()
		repos, err := host.GetBranches(t.Context(), repo2)
		require.NoError(t, err)
		assert.Empty(t, repos)
	})
}

func TestGitlabGetBranchesAfter404(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		defaultRef  string
		allBranches bool
		pages       map[string]string
		listStatus  int
		wantBranch  bool
		wantErr     bool
	}{
		{
			name:       "default branch 404 and listing unavailable",
			defaultRef: "main",
			wantErr:    true,
		},
		{
			name:       "default branch recovered on second page",
			defaultRef: "main",
			pages: map[string]string{
				"":  `[{"name":"dev","commit":{"id":"abc"}}]`,
				"2": `[{"name":"main","commit":{"id":"def"}}]`,
			},
			wantBranch: true,
		},
		{
			name:       "configured branch confirmed absent despite a different default branch",
			defaultRef: "main",
			pages:      map[string]string{"": `[{"name":"dev","default":true,"commit":{"id":"abc"}}]`},
		},
		{
			name:       "branch flagged default selected when no name is configured",
			pages:      map[string]string{"": `[{"name":"dev","commit":{"id":"abc"}},{"name":"main","default":true,"commit":{"id":"def"}}]`},
			wantBranch: true,
		},
		{
			name:  "empty repository with default-only discovery",
			pages: map[string]string{"": `[]`},
		},
		{
			name: "first page 404 without a default branch in default-only discovery",
		},
		{
			name:       "first page 403 without a default branch",
			listStatus: http.StatusForbidden,
			wantErr:    true,
		},
		{
			name:    "populated repository without an identifiable default branch",
			pages:   map[string]string{"": `[{"name":"dev","commit":{"id":"abc"}}]`},
			wantErr: true,
		},
		{
			name:        "all branches listing 404 with a configured default branch",
			defaultRef:  "main",
			allBranches: true,
			wantErr:     true,
		},
		{
			name:       "empty branch listing with a configured default branch name",
			defaultRef: "main",
			pages:      map[string]string{"": `[]`},
		},
		{
			name:        "later page returns 404 without a default branch",
			allBranches: true,
			pages:       map[string]string{"": `[{"name":"main","commit":{"id":"def"}}]`, "2": ""},
			wantErr:     true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path != "/api/v4/projects/1/repository/branches" {
					http.NotFound(w, r)
					return
				}
				if c.listStatus != 0 {
					w.WriteHeader(c.listStatus)
					return
				}
				page := r.URL.Query().Get("page")
				body := c.pages[page]
				if _, hasSecondPage := c.pages["2"]; page == "" && hasSecondPage {
					w.Header().Set("X-Next-Page", "2")
				}
				if body == "" {
					http.NotFound(w, r)
					return
				}
				_, err := io.WriteString(w, body)
				assert.NoError(t, err)
			}))
			t.Cleanup(ts.Close)

			provider, err := NewGitlabProvider("group", "test-token", ts.URL, c.allBranches, false, false, false, false, "", "", nil, "", "")
			require.NoError(t, err)
			repos, err := provider.GetBranches(t.Context(), &Repository{RepositoryId: int64(1), Branch: c.defaultRef})
			switch {
			case c.wantErr:
				require.Error(t, err)
				assert.Nil(t, repos)
			case c.wantBranch:
				require.NoError(t, err)
				require.Len(t, repos, 1)
				assert.Equal(t, "main", repos[0].Branch)
			default:
				require.NoError(t, err)
				assert.Empty(t, repos)
			}
		})
	}
}

func TestGetBranchesTLS(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		tlsInsecure bool
		passCerts   bool
		requireErr  bool
	}{
		{
			name:        "TLS Insecure: true, No Certs",
			tlsInsecure: true,
			passCerts:   false,
			requireErr:  false,
		},
		{
			name:        "TLS Insecure: true, With Certs",
			tlsInsecure: true,
			passCerts:   true,
			requireErr:  false,
		},
		{
			name:        "TLS Insecure: false, With Certs",
			tlsInsecure: false,
			passCerts:   true,
			requireErr:  false,
		},
		{
			name:        "TLS Insecure: false, No Certs",
			tlsInsecure: false,
			passCerts:   false,
			requireErr:  true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gitlabMockHandler(t)(w, r)
			}))
			defer ts.Close()

			var certs []byte
			if test.passCerts {
				for _, cert := range ts.TLS.Certificates {
					for _, c := range cert.Certificate {
						parsedCert, err := x509.ParseCertificate(c)
						require.NoError(t, err, "Failed to parse certificate")
						certs = append(certs, pem.EncodeToMemory(&pem.Block{
							Type:  "CERTIFICATE",
							Bytes: parsedCert.Raw,
						})...)
					}
				}
			}

			host, err := NewGitlabProvider("test-argocd-proton", "", ts.URL, false, true, true, false, test.tlsInsecure, "", "", certs, "", "")
			require.NoError(t, err)
			repo := &Repository{
				RepositoryId: int64(27084533),
				Branch:       "master",
			}
			_, err = host.GetBranches(t.Context(), repo)
			if test.requireErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestNewGitlabProvider_Proxy(t *testing.T) {
	t.Parallel()
	targetTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v4" || r.URL.Path == "/api/v4/" {
			_, _ = w.Write([]byte(`{}`))
			return
		}
		// Return a branch list that won't cause panic
		// We need to check if the request is for listing branches (returns array) or getting one (returns object)
		if strings.Contains(r.URL.Path, "/repository/branches/master") {
			_, _ = w.Write([]byte(`{"name":"master","commit":{"id":"123456"}}`))
		} else {
			_, _ = w.Write([]byte(`[{"name":"master","commit":{"id":"123456"}}]`))
		}
	}))
	defer targetTS.Close()

	proxyCalled := 0
	proxyTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyCalled++
		r.RequestURI = ""
		u, _ := url.Parse(targetTS.URL)
		r.URL.Scheme = u.Scheme
		r.URL.Host = u.Host
		r.Host = u.Host

		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer resp.Body.Close()
		for k, vv := range resp.Header {
			for _, v := range vv {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	defer proxyTS.Close()

	targetURL := "http://gitlab.example.com"

	provider, err := NewGitlabProvider("test-org", "test-token", targetURL, false, false, false, false, false, "", "", nil, proxyTS.URL, "")
	require.NoError(t, err)
	require.NotNil(t, provider)

	repo := &Repository{
		Organization: "test-org",
		Repository:   "test-repo",
		Branch:       "master",
		RepositoryId: 1,
	}
	_, err = provider.GetBranches(t.Context(), repo)
	require.NoError(t, err)

	assert.Positive(t, proxyCalled, "Proxy should have been called")
}

func TestGitlabListReposPaginationWithoutTotals(t *testing.T) {
	t.Parallel()

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v4/groups/group/projects" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Per-Page", "100")
		var body string
		switch r.URL.Query().Get("page") {
		case "", "1":
			w.Header().Set("X-Page", "1")
			w.Header().Set("X-Next-Page", "2")
			body = `[{"id":1,"path":"first","namespace":{"full_path":"group"}}]`
		case "2":
			w.Header().Set("X-Page", "2")
			w.Header().Set("X-Next-Page", "3")
			body = `[{"id":2,"path":"second","namespace":{"full_path":"group"}}]`
		case "3":
			w.Header().Set("X-Page", "3")
			w.Header().Set("X-Next-Page", "")
			body = `[{"id":3,"path":"third","namespace":{"full_path":"group"}}]`
		default:
			http.NotFound(w, r)
			return
		}
		_, err := io.WriteString(w, body)
		assert.NoError(t, err)
	}))
	defer ts.Close()

	provider, err := NewGitlabProvider("group", "", ts.URL, false, true, true, false, false, "", "", nil, "", "")
	require.NoError(t, err)
	repos, err := provider.ListRepos(t.Context(), "https")
	require.NoError(t, err)

	names := []string{}
	for _, repo := range repos {
		names = append(names, repo.Repository)
	}
	assert.Equal(t, []string{"first", "second", "third"}, names)
}
