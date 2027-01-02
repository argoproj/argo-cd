package admin

import (
	"context"
	"fmt"
	"reflect"
	"strings"

	log "github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	cmdutil "github.com/argoproj/argo-cd/v3/cmd/util"
	"github.com/argoproj/argo-cd/v3/common"
	argocdclient "github.com/argoproj/argo-cd/v3/pkg/apiclient"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application"
	"github.com/argoproj/argo-cd/v3/util/errors"
)

const (
	// YamlSeparator separates sections of a YAML file
	yamlSeparator = "---\n"

	applicationsetNamespacesCmdParamsKey = "applicationsetcontroller.namespaces"
	applicationNamespacesCmdParamsKey    = "application.namespaces"
)

var (
	configMapResource       = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}
	secretResource          = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "secrets"}
	applicationsResource    = schema.GroupVersionResource{Group: application.Group, Version: "v1alpha1", Resource: application.ApplicationPlural}
	appprojectsResource     = schema.GroupVersionResource{Group: application.Group, Version: "v1alpha1", Resource: application.AppProjectPlural}
	appplicationSetResource = schema.GroupVersionResource{Group: application.Group, Version: "v1alpha1", Resource: application.ApplicationSetPlural}
)

type argocdAdditionalNamespaces struct {
	applicationNamespaces    []string
	applicationsetNamespaces []string
}

type argoCDClientsets struct {
	configMaps      dynamic.ResourceInterface
	secrets         dynamic.ResourceInterface
	applications    dynamic.ResourceInterface
	projects        dynamic.ResourceInterface
	applicationSets dynamic.ResourceInterface
}

// NewAdminCommand returns a new instance of an argocd command
func NewAdminCommand(clientOpts *argocdclient.ClientOptions) *cobra.Command {
	pathOpts := clientcmd.NewDefaultPathOptions()

	command := &cobra.Command{
		Use:               "admin",
		Short:             "Contains a set of commands useful for Argo CD administrators and requires direct Kubernetes access",
		DisableAutoGenTag: true,
		Run: func(c *cobra.Command, args []string) {
			c.HelpFunc()(c, args)
		},
		Example: `# Access the Argo CD web UI
$ argocd admin dashboard

# Reset the initial admin password
$ argocd admin initial-password reset
`,
	}

	command.AddCommand(NewClusterCommand(clientOpts, pathOpts))
	command.AddCommand(NewProjectsCommand())
	command.AddCommand(NewSettingsCommand())
	command.AddCommand(NewAppCommand(clientOpts))
	command.AddCommand(NewRepoCommand())
	command.AddCommand(NewImportCommand())
	command.AddCommand(NewExportCommand())
	command.AddCommand(NewDashboardCommand(clientOpts))
	command.AddCommand(NewNotificationsCommand())
	command.AddCommand(NewInitialPasswordCommand())
	command.AddCommand(NewRedisInitialPasswordCommand())

	command.Flags().StringVar(&cmdutil.LogFormat, "logformat", "json", "Set the logging format. One of: json|text")
	command.Flags().StringVar(&cmdutil.LogLevel, "loglevel", "info", "Set the logging level. One of: debug|info|warn|error")
	return command
}

func newArgoCDClientsets(config *rest.Config, namespace string) *argoCDClientsets {
	dynamicIf, err := dynamic.NewForConfig(config)
	errors.CheckError(err)

	return &argoCDClientsets{
		configMaps:      dynamicIf.Resource(configMapResource).Namespace(namespace),
		secrets:         dynamicIf.Resource(secretResource).Namespace(namespace),
		applications:    dynamicIf.Resource(applicationsResource).Namespace(namespace),
		projects:        dynamicIf.Resource(appprojectsResource).Namespace(namespace),
		applicationSets: dynamicIf.Resource(appplicationSetResource).Namespace(namespace),
	}
}

// isArgoCDSecret returns whether or not the given secret is a part of Argo CD configuration
// (e.g. argocd-secret, repo credentials, or cluster credentials)
func isArgoCDSecret(un unstructured.Unstructured) bool {
	secretName := un.GetName()
	if secretName == common.ArgoCDSecretName {
		return true
	}
	if labels := un.GetLabels(); labels != nil {
		if _, ok := labels[common.LabelKeySecretType]; ok {
			return true
		}
	}
	if annotations := un.GetAnnotations(); annotations != nil {
		if annotations[common.AnnotationKeyManagedBy] == common.AnnotationValueManagedByArgoCD {
			return true
		}
	}
	return false
}

// isArgoCDConfigMap returns true if the configmap name is one of argo cd's well known configmaps
func isArgoCDConfigMap(name string) bool {
	switch name {
	case common.ArgoCDConfigMapName, common.ArgoCDRBACConfigMapName, common.ArgoCDKnownHostsConfigMapName, common.ArgoCDTLSCertsConfigMapName, common.ArgoCDClusterCAConfigMapName:
		return true
	}
	return false
}

// specsEqual returns if the spec, data, labels, annotations, and finalizers of the two
// supplied objects are equal, indicating that no update is necessary during importing
func specsEqual(left, right unstructured.Unstructured) bool {
	leftAnnotation := left.GetAnnotations()
	rightAnnotation := right.GetAnnotations()
	delete(leftAnnotation, corev1.LastAppliedConfigAnnotation)
	delete(rightAnnotation, corev1.LastAppliedConfigAnnotation)
	if !reflect.DeepEqual(leftAnnotation, rightAnnotation) {
		return false
	}
	if !reflect.DeepEqual(left.GetLabels(), right.GetLabels()) {
		return false
	}
	if !reflect.DeepEqual(left.GetFinalizers(), right.GetFinalizers()) {
		return false
	}
	switch left.GetKind() {
	case "Secret", "ConfigMap":
		leftData, _, _ := unstructured.NestedMap(left.Object, "data")
		rightData, _, _ := unstructured.NestedMap(right.Object, "data")
		return reflect.DeepEqual(leftData, rightData)
	case application.AppProjectKind:
		leftSpec, _, _ := unstructured.NestedMap(left.Object, "spec")
		rightSpec, _, _ := unstructured.NestedMap(right.Object, "spec")
		return reflect.DeepEqual(leftSpec, rightSpec)
	case application.ApplicationKind:
		leftSpec, _, _ := unstructured.NestedMap(left.Object, "spec")
		rightSpec, _, _ := unstructured.NestedMap(right.Object, "spec")
		leftStatus, _, _ := unstructured.NestedMap(left.Object, "status")
		rightStatus, _, _ := unstructured.NestedMap(right.Object, "status")
		// reconciledAt and observedAt are constantly changing and we ignore any diff there
		delete(leftStatus, "reconciledAt")
		delete(rightStatus, "reconciledAt")
		delete(leftStatus, "observedAt")
		delete(rightStatus, "observedAt")
		return reflect.DeepEqual(leftSpec, rightSpec) && reflect.DeepEqual(leftStatus, rightStatus)
	}
	return false
}

type resolveNamespacesOptions struct {
	// applicationNamespaces and applicationsetNamespaces are the values given on the command line.
	applicationNamespaces    []string
	applicationsetNamespaces []string
	// allowMissingConfigMap makes a missing argocd-cmd-params-cm fall back to the control plane
	// namespace instead of failing.
	allowMissingConfigMap bool
}

// resolveAdditionalNamespaces returns the namespaces given on the command line, and takes the ones
// that were not given from argocd-cmd-params-cm.
func resolveAdditionalNamespaces(ctx context.Context, configMapsClient dynamic.ResourceInterface, opts resolveNamespacesOptions) (*argocdAdditionalNamespaces, error) {
	resolved := argocdAdditionalNamespaces{
		applicationNamespaces:    opts.applicationNamespaces,
		applicationsetNamespaces: opts.applicationsetNamespaces,
	}
	missingApplicationNamespaces := len(resolved.applicationNamespaces) == 0
	missingApplicationsetNamespaces := len(resolved.applicationsetNamespaces) == 0
	if !missingApplicationNamespaces && !missingApplicationsetNamespaces {
		return &resolved, nil
	}

	fromConfigMap, err := getAdditionalNamespaces(ctx, configMapsClient)
	if apierrors.IsNotFound(err) {
		if !opts.allowMissingConfigMap {
			return nil, fmt.Errorf("%w. Pass both --application-namespaces and --applicationset-namespaces to skip reading it. "+
				"If there are no additional namespaces, pass the control plane namespace to both flags", err)
		}
		warnAboutControlPlaneNamespaceFallback(missingApplicationNamespaces, missingApplicationsetNamespaces)
		fromConfigMap = &argocdAdditionalNamespaces{applicationNamespaces: []string{}, applicationsetNamespaces: []string{}}
	} else if err != nil {
		return nil, err
	}

	if missingApplicationNamespaces {
		resolved.applicationNamespaces = fromConfigMap.applicationNamespaces
	}
	if missingApplicationsetNamespaces {
		resolved.applicationsetNamespaces = fromConfigMap.applicationsetNamespaces
	}
	return &resolved, nil
}

func warnAboutControlPlaneNamespaceFallback(missingApplicationNamespaces, missingApplicationsetNamespaces bool) {
	kinds := []string{}
	flags := []string{}
	if missingApplicationNamespaces {
		kinds = append(kinds, "Applications")
		flags = append(flags, "--application-namespaces")
	}
	if missingApplicationsetNamespaces {
		kinds = append(kinds, "ApplicationSets")
		flags = append(flags, "--applicationset-namespaces")
	}
	log.Warnf("ConfigMap %s not found, only %s in the control plane namespace are exported. Use %s to export them from other namespaces",
		common.ArgoCDCmdParamsConfigMapName, strings.Join(kinds, " and "), strings.Join(flags, " and "))
}

// getAdditionalNamespaces reads the additional namespaces from argocd-cmd-params-cm.
func getAdditionalNamespaces(ctx context.Context, configMapsClient dynamic.ResourceInterface) (*argocdAdditionalNamespaces, error) {
	applicationNamespaces := make([]string, 0)
	applicationsetNamespaces := make([]string, 0)

	un, err := configMapsClient.Get(ctx, common.ArgoCDCmdParamsConfigMapName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("error getting %s: %w", common.ArgoCDCmdParamsConfigMapName, err)
	}
	var cm corev1.ConfigMap
	err = runtime.DefaultUnstructuredConverter.FromUnstructured(un.Object, &cm)
	if err != nil {
		return nil, fmt.Errorf("error converting %s: %w", common.ArgoCDCmdParamsConfigMapName, err)
	}

	namespacesListFromString := func(namespaces string) []string {
		listOfNamespaces := []string{}

		ss := strings.SplitSeq(namespaces, ",")

		for namespace := range ss {
			if namespace != "" {
				listOfNamespaces = append(listOfNamespaces, strings.TrimSpace(namespace))
			}
		}

		return listOfNamespaces
	}

	if strNamespaces, ok := cm.Data[applicationNamespacesCmdParamsKey]; ok {
		applicationNamespaces = namespacesListFromString(strNamespaces)
	}

	if strNamespaces, ok := cm.Data[applicationsetNamespacesCmdParamsKey]; ok {
		applicationsetNamespaces = namespacesListFromString(strNamespaces)
	}

	return &argocdAdditionalNamespaces{
		applicationNamespaces:    applicationNamespaces,
		applicationsetNamespaces: applicationsetNamespaces,
	}, nil
}
