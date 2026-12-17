package broadcast

import (
	"testing"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/cache"

	appv1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
)

func TestBroadcasterHandler_SubscribeUnsubscribe(t *testing.T) {
	t.Parallel()
	broadcaster := NewHandler[appv1.Application, appv1.ApplicationWatchEvent](
		func(app *appv1.Application, eventType watch.EventType) *appv1.ApplicationWatchEvent {
			return &appv1.ApplicationWatchEvent{Application: *app, Type: eventType}
		},
		func(app *appv1.Application) log.Fields {
			return log.Fields{"application": app.Name}
		},
	)

	subscriber := make(chan *appv1.ApplicationWatchEvent)
	unsubscribe := broadcaster.Subscribe(subscriber)

	assert.Len(t, broadcaster.subscribers, 1)

	unsubscribe()
	assert.Empty(t, broadcaster.subscribers)
}

func TestBroadcasterHandler_ReceiveEvents(t *testing.T) {
	t.Parallel()
	broadcaster := NewHandler[appv1.Application, appv1.ApplicationWatchEvent](
		func(app *appv1.Application, eventType watch.EventType) *appv1.ApplicationWatchEvent {
			return &appv1.ApplicationWatchEvent{Application: *app, Type: eventType}
		},
		func(app *appv1.Application) log.Fields {
			return log.Fields{"application": app.Name}
		},
	)

	subscriber1 := make(chan *appv1.ApplicationWatchEvent, 1000)
	subscriber2 := make(chan *appv1.ApplicationWatchEvent, 1000)

	_ = broadcaster.Subscribe(subscriber1)
	_ = broadcaster.Subscribe(subscriber2)

	firstReceived := false
	secondReceived := false

	go broadcaster.OnAdd(&appv1.Application{}, false)

	for {
		select {
		case <-time.After(1 * time.Second):
			t.Error("timeout expired")
			return
		case <-subscriber1:
			firstReceived = true
		case <-subscriber2:
			secondReceived = true
		}
		if firstReceived && secondReceived {
			return
		}
	}
}

func TestBroadcasterHandler_OnDelete(t *testing.T) {
	t.Parallel()
	app := &appv1.Application{ObjectMeta: metav1.ObjectMeta{Name: "my-app", Namespace: "argocd"}}

	tests := []struct {
		name string
		obj  any
	}{
		{name: "object", obj: app},
		// A delete the informer missed is detected on relist and delivered as a tombstone.
		{name: "tombstone", obj: cache.DeletedFinalStateUnknown{Key: "argocd/my-app", Obj: app}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			broadcaster := NewHandler[appv1.Application, appv1.ApplicationWatchEvent](
				func(app *appv1.Application, eventType watch.EventType) *appv1.ApplicationWatchEvent {
					return &appv1.ApplicationWatchEvent{Application: *app, Type: eventType}
				},
				func(app *appv1.Application) log.Fields {
					return log.Fields{"application": app.Name}
				},
			)
			subscriber := make(chan *appv1.ApplicationWatchEvent, 1)
			_ = broadcaster.Subscribe(subscriber)

			broadcaster.OnDelete(tt.obj)

			select {
			case event := <-subscriber:
				assert.Equal(t, watch.Deleted, event.Type)
				assert.Equal(t, "my-app", event.Application.Name)
			default:
				t.Fatal("no DELETED event was broadcast")
			}
		})
	}
}
