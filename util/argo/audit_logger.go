package argo

import (
	"context"
	"fmt"
	"time"

	log "github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
)

// eventTimeout bounds the creation of an audit event. The destination cluster client used by
// LogResourceEvent has no request timeout of its own.
const eventTimeout = 10 * time.Second

type AuditLogger struct {
	kIf            kubernetes.Interface
	component      string
	enableEventLog map[string]bool
	// eventTimeout bounds each request that creates an audit event.
	eventTimeout time.Duration
}

type EventInfo struct {
	Type   string
	Reason string
}

type ObjectRef struct {
	Name            string
	Namespace       string
	ResourceVersion string
	UID             types.UID
}

const (
	EventReasonStatusRefreshed    = "StatusRefreshed"
	EventReasonResourceCreated    = "ResourceCreated"
	EventReasonResourceUpdated    = "ResourceUpdated"
	EventReasonResourceDeleted    = "ResourceDeleted"
	EventReasonResourceActionRan  = "ResourceActionRan"
	EventReasonOperationStarted   = "OperationStarted"
	EventReasonOperationCompleted = "OperationCompleted"
)

// eventNamespaceForInvolvedObject returns the namespace to store an Event in.
// Events are namespaced API objects; cluster-scoped resources (ClusterRole, PV, etc.)
// have no namespace on InvolvedObject, so Kubernetes convention is to record the
// Event in "default". kubectl describe matches events by involvedObject ref, not event namespace.
func eventNamespaceForInvolvedObject(objNamespace string) string {
	if objNamespace == "" {
		return metav1.NamespaceDefault
	}
	return objNamespace
}

// logEvent creates a Kubernetes Event for the given object. kIf selects which cluster
// receives the Event: when nil, l.kIf is used (the Argo CD control-plane client, for
// Application, AppProject, and ApplicationSet events). Callers pass a non-nil kIf when
// recording events for managed workload resources on the application's destination cluster.
func (l *AuditLogger) logEvent(ctx context.Context, kIf kubernetes.Interface, objMeta ObjectRef, gvk schema.GroupVersionKind, info EventInfo, message string, logFields map[string]string, eventLabels map[string]string) {
	if kIf == nil {
		kIf = l.kIf
	}

	logCtx := log.WithFields(log.Fields{
		"type":   info.Type,
		"reason": info.Reason,
	})
	for field, val := range logFields {
		logCtx = logCtx.WithField(field, val)
	}

	switch gvk.Kind {
	case application.ApplicationKind:
		logCtx = logCtx.WithField("application", objMeta.Name)
	case application.AppProjectKind:
		logCtx = logCtx.WithField("project", objMeta.Name)
	default:
		logCtx = logCtx.WithField("name", objMeta.Name)
	}
	t := metav1.Time{Time: time.Now()}

	eventNamespace := eventNamespaceForInvolvedObject(objMeta.Namespace)

	event := corev1.Event{
		Name:        fmt.Sprintf("%v.%x", objMeta.Name, t.UnixNano()),
		Labels:      eventLabels,
		Annotations: logFields,
		Source: corev1.EventSource{
			Component: l.component,
		},
		InvolvedObject: corev1.ObjectReference{
			Kind:            gvk.Kind,
			Name:            objMeta.Name,
			Namespace:       objMeta.Namespace,
			ResourceVersion: objMeta.ResourceVersion,
			APIVersion:      gvk.GroupVersion().String(),
			UID:             objMeta.UID,
		},
		FirstTimestamp: t,
		LastTimestamp:  t,
		Count:          1,
		Message:        message,
		Type:           info.Type,
		Reason:         info.Reason,
	}
	logCtx.Info(message)
	_, err := kIf.CoreV1().Events(eventNamespace).Create(ctx, &event, metav1.CreateOptions{})
	if err != nil {
		logCtx.Errorf("Unable to create audit event: %v", err)
		return
	}
}

// eventContext returns the context for writing an audit event. The action being audited has
// already happened, so a caller that disconnects or a reconcile that ends must not cancel the
// record; the timeout keeps an unresponsive API server from blocking the caller. Values such as
// the trace span are kept.
func (l *AuditLogger) eventContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), l.eventTimeout)
}

func (l *AuditLogger) enableK8SEventLog(info EventInfo) bool {
	return l.enableEventLog["all"] || l.enableEventLog[info.Reason]
}

func (l *AuditLogger) LogAppEvent(ctx context.Context, app *v1alpha1.Application, info EventInfo, message, user string, eventLabels map[string]string) {
	if !l.enableK8SEventLog(info) {
		return
	}

	objectMeta := ObjectRef{
		Name:            app.Name,
		Namespace:       app.Namespace,
		ResourceVersion: app.ResourceVersion,
		UID:             app.UID,
	}
	fields := map[string]string{
		"dest-server":    app.Spec.Destination.Server,
		"dest-namespace": app.Spec.Destination.Namespace,
	}
	if user != "" {
		fields["user"] = user
	}
	ctx, cancel := l.eventContext(ctx)
	defer cancel()
	l.logEvent(ctx, nil, objectMeta, v1alpha1.ApplicationSchemaGroupVersionKind, info, message, fields, eventLabels)
}

func (l *AuditLogger) LogAppSetEvent(ctx context.Context, app *v1alpha1.ApplicationSet, info EventInfo, message, user string) {
	if !l.enableK8SEventLog(info) {
		return
	}

	objectMeta := ObjectRef{
		Name:            app.Name,
		Namespace:       app.Namespace,
		ResourceVersion: app.ResourceVersion,
		UID:             app.UID,
	}
	fields := map[string]string{}
	if user != "" {
		fields["user"] = user
	}
	ctx, cancel := l.eventContext(ctx)
	defer cancel()
	l.logEvent(ctx, nil, objectMeta, v1alpha1.ApplicationSetSchemaGroupVersionKind, info, message, fields, nil)
}

// LogResourceEvent records an audit event on the destination cluster where the resource lives.
// kubeClient must be a client for the application's destination cluster.
func (l *AuditLogger) LogResourceEvent(ctx context.Context, kubeClient kubernetes.Interface, res *v1alpha1.ResourceNode, info EventInfo, message, user string) {
	if !l.enableK8SEventLog(info) {
		return
	}

	objectMeta := ObjectRef{
		Name:            res.Name,
		Namespace:       res.Namespace,
		ResourceVersion: res.ResourceVersion,
		UID:             types.UID(res.UID),
	}
	fields := map[string]string{}
	if user != "" {
		fields["user"] = user
	}
	ctx, cancel := l.eventContext(ctx)
	defer cancel()
	l.logEvent(ctx, kubeClient, objectMeta, schema.GroupVersionKind{
		Group:   res.Group,
		Version: res.Version,
		Kind:    res.Kind,
	}, info, message, fields, nil)
}

func (l *AuditLogger) LogAppProjEvent(ctx context.Context, proj *v1alpha1.AppProject, info EventInfo, message, user string) {
	if !l.enableK8SEventLog(info) {
		return
	}

	objectMeta := ObjectRef{
		Name:            proj.Name,
		Namespace:       proj.Namespace,
		ResourceVersion: proj.ResourceVersion,
		UID:             proj.UID,
	}
	fields := map[string]string{}
	if user != "" {
		fields["user"] = user
	}
	ctx, cancel := l.eventContext(ctx)
	defer cancel()
	l.logEvent(ctx, nil, objectMeta, v1alpha1.AppProjectSchemaGroupVersionKind, info, message, fields, nil)
}

func NewAuditLogger(kIf kubernetes.Interface, component string, enableK8sEvent []string) *AuditLogger {
	return &AuditLogger{
		kIf:            kIf,
		component:      component,
		enableEventLog: setK8sEventList(enableK8sEvent),
		eventTimeout:   eventTimeout,
	}
}

func setK8sEventList(enableK8sEvent []string) map[string]bool {
	enableK8sEventList := make(map[string]bool)

	for _, event := range enableK8sEvent {
		switch event {
		case "all":
			enableK8sEventList = map[string]bool{
				"all": true,
			}
			return enableK8sEventList
		case "none":
			enableK8sEventList = map[string]bool{}
			return enableK8sEventList
		}

		enableK8sEventList[event] = true
	}

	return enableK8sEventList
}

func DefaultEnableEventList() []string {
	return []string{"all"}
}
