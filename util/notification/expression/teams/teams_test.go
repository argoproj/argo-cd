package teams

import (
	"encoding/json"
	"testing"

	"github.com/argoproj/notifications-engine/pkg/services"
	"github.com/argoproj/notifications-engine/pkg/templates"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/argoproj/argo-cd/v3/util/notification/expression/shared"
)

func TestNewExprs(t *testing.T) {
	t.Parallel()

	exprs := NewExprs(&unstructured.Unstructured{})

	require.Len(t, exprs, 4)
	for _, name := range []string{
		"StatusCard",
		"HeaderPanel",
		"SummaryPanel",
		"ApplicationLink",
	} {
		require.Contains(t, exprs, name)
	}
}

func TestInvalidApplication(t *testing.T) {
	t.Parallel()

	app := &unstructured.Unstructured{
		Object: map[string]any{
			"spec": map[string]any{
				"destination": "invalid",
			},
		},
	}

	_, err := shared.GetApplication(app)
	require.Error(t, err)

	exprs := NewExprs(app)

	tests := []struct {
		name string
		call func()
	}{
		{
			name: "StatusCard",
			call: func() {
				exprs["StatusCard"].(func(any) string)("https://argocd.example.com")
			},
		},
		{
			name: "HeaderPanel",
			call: func() {
				exprs["HeaderPanel"].(func() string)()
			},
		},
		{
			name: "SummaryPanel",
			call: func() {
				exprs["SummaryPanel"].(func() string)()
			},
		},
		{
			name: "ApplicationLink",
			call: func() {
				exprs["ApplicationLink"].(func(any) string)("https://argocd.example.com")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.PanicsWithError(t, err.Error(), tt.call)
		})
	}
}

func TestStatusCardTemplate(t *testing.T) {
	t.Parallel()

	app := testApplication(map[string]any{
		"status":   "Synced",
		"revision": "abc123",
	})
	app.Object["status"].(map[string]any)["operationState"] = map[string]any{
		"phase": "Succeeded",
	}

	svc, err := templates.NewService(map[string]services.Notification{
		"app-status-card": {
			TeamsWorkflows: &services.TeamsWorkflowsNotification{
				AdaptiveCard: "{{ call .teams.StatusCard .context.argocdUrl }}",
			},
		},
	})
	require.NoError(t, err)

	notification, err := svc.FormatNotification(map[string]any{
		"teams": NewExprs(app),
		"context": map[string]any{
			"argocdUrl": "https://argocd.example.com",
		},
	}, "app-status-card")
	require.NoError(t, err)
	require.NotNil(t, notification.TeamsWorkflows)

	var card adaptiveCard
	require.NoError(t, json.Unmarshal(
		[]byte(notification.TeamsWorkflows.AdaptiveCard), &card,
	))

	require.Equal(t, "AdaptiveCard", card.Type)
	require.Equal(t, adaptiveCardVersion, card.Version)
	require.Len(t, card.Body, 2)
	require.Equal(t, "✅ Deployment succeeded", card.Body[0].Text)
	require.Equal(t, "FactSet", card.Body[1].Type)
	require.Len(t, card.Actions, 1)
	require.Equal(t,
		"https://argocd.example.com/applications/guestbook",
		card.Actions[0].URL,
	)
}

func TestStatusCard(t *testing.T) {
	t.Parallel()

	app := testApplication(map[string]any{
		"status":   "Synced",
		"revision": "abc123",
	})
	app.Object["status"].(map[string]any)["operationState"] = map[string]any{
		"phase": "Succeeded",
	}

	exprs := NewExprs(app)

	statusCard, ok := exprs["StatusCard"].(func(any) string)
	require.True(t, ok)

	actual := statusCard("https://argocd.example.com/")

	require.JSONEq(t, `{
		"type": "AdaptiveCard",
		"version": "1.4",
		"body": [
			{
				"type": "TextBlock",
				"text": "✅ Deployment succeeded",
				"size": "Large",
				"weight": "Bolder",
				"wrap": true
			},
			{
				"type": "FactSet",
				"facts": [
					{"title": "Application", "value": "guestbook"},
					{"title": "Target Namespace", "value": "guestbook"},
					{"title": "Sync Status", "value": "Synced"},
					{"title": "Health Status", "value": "Healthy"},
					{"title": "Revision", "value": "abc123"}
				]
			}
		],
		"actions": [
			{
				"type": "Action.OpenUrl",
				"title": "View in Argo CD",
				"url": "https://argocd.example.com/applications/guestbook"
			}
		]
	}`, actual)
}

func TestStatusCardWithoutArgoCDURL(t *testing.T) {
	t.Parallel()

	app := testApplication(map[string]any{
		"status":   "Synced",
		"revision": "abc123",
	})
	app.Object["status"].(map[string]any)["operationState"] = map[string]any{
		"phase": "Succeeded",
	}

	exprs := NewExprs(app)
	statusCard, ok := exprs["StatusCard"].(func(any) string)
	require.True(t, ok)

	var card adaptiveCard
	require.NoError(t, json.Unmarshal([]byte(statusCard("")), &card))
	require.Empty(t, card.Actions)
}

func TestHeaderPanel(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		phase    string
		sync     string
		health   string
		expected string
	}{
		{
			name:     "sync failed",
			phase:    "Failed",
			sync:     "OutOfSync",
			health:   "Healthy",
			expected: "❌ Sync failed",
		},
		{
			name:     "sync error",
			phase:    "Error",
			sync:     "Unknown",
			health:   "Healthy",
			expected: "❌ Sync failed",
		},
		{
			name:     "operation running while degraded",
			phase:    "Running",
			sync:     "OutOfSync",
			health:   "Degraded",
			expected: "⚙️ Sync in progress",
		},
		{
			name:     "application degraded",
			sync:     "OutOfSync",
			health:   "Degraded",
			expected: "🔴 Application degraded",
		},
		{
			name:     "operation running",
			phase:    "Running",
			sync:     "OutOfSync",
			health:   "Healthy",
			expected: "⚙️ Sync in progress",
		},
		{
			name:     "health progressing",
			sync:     "OutOfSync",
			health:   "Progressing",
			expected: "⏳ Application progressing",
		},
		{
			name:     "deployment succeeded",
			phase:    "Succeeded",
			sync:     "Synced",
			health:   "Healthy",
			expected: "✅ Deployment succeeded",
		},
		{
			name:     "application out of sync",
			sync:     "OutOfSync",
			health:   "Healthy",
			expected: "🔄 Application out of sync",
		},
		{
			name:     "sync status unknown",
			sync:     "Unknown",
			health:   "Healthy",
			expected: "⚠️ Sync status unknown",
		},
		{
			name:     "default",
			health:   "Healthy",
			expected: "Argo CD application status",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			app := testApplication(map[string]any{
				"status":   tt.sync,
				"revision": "abc123",
			})

			status := app.Object["status"].(map[string]any)
			status["health"] = map[string]any{
				"status": tt.health,
			}
			if tt.phase != "" {
				status["operationState"] = map[string]any{
					"phase": tt.phase,
				}
			}

			exprs := NewExprs(app)
			headerPanel, ok := exprs["HeaderPanel"].(func() string)
			require.True(t, ok)

			var panel adaptiveCardElement
			require.NoError(t, json.Unmarshal([]byte(headerPanel()), &panel))
			require.Equal(t, tt.expected, panel.Text)
		})
	}
}

func TestSummaryPanel(t *testing.T) {
	t.Parallel()

	exprs := NewExprs(testApplication(map[string]any{
		"status":   "Synced",
		"revision": "abc123",
	}))

	summaryPanel, ok := exprs["SummaryPanel"].(func() string)
	require.True(t, ok)

	require.JSONEq(t, `{
		"type": "FactSet",
		"facts": [
			{"title": "Application", "value": "guestbook"},
			{"title": "Target Namespace", "value": "guestbook"},
			{"title": "Sync Status", "value": "Synced"},
			{"title": "Health Status", "value": "Healthy"},
			{"title": "Revision", "value": "abc123"}
		]
	}`, summaryPanel())
}

func TestSummaryPanelMultiSource(t *testing.T) {
	t.Parallel()

	exprs := NewExprs(testApplication(map[string]any{
		"status": "Synced",
		"revisions": []any{
			"abc123",
			"def456",
		},
	}))

	summaryPanel, ok := exprs["SummaryPanel"].(func() string)
	require.True(t, ok)

	require.JSONEq(t, `{
		"type": "FactSet",
		"facts": [
			{"title": "Application", "value": "guestbook"},
			{"title": "Target Namespace", "value": "guestbook"},
			{"title": "Sync Status", "value": "Synced"},
			{"title": "Health Status", "value": "Healthy"},
			{"title": "Revisions", "value": "abc123, def456"}
		]
	}`, summaryPanel())
}

func TestApplicationLink(t *testing.T) {
	t.Parallel()

	exprs := NewExprs(testApplication(nil))

	applicationLink, ok := exprs["ApplicationLink"].(func(any) string)
	require.True(t, ok)

	require.JSONEq(t, `{
		"type": "Action.OpenUrl",
		"title": "View in Argo CD",
		"url": "https://argocd.example.com/applications/guestbook"
	}`, applicationLink("https://argocd.example.com/"))
}

func TestApplicationLinkWithApplicationNamespace(t *testing.T) {
	t.Parallel()

	app := testApplication(nil)
	app.SetNamespace("team-a")

	exprs := NewExprs(app)
	applicationLink, ok := exprs["ApplicationLink"].(func(any) string)
	require.True(t, ok)

	require.JSONEq(t, `{
		"type": "Action.OpenUrl",
		"title": "View in Argo CD",
		"url": "https://argocd.example.com/applications/team-a/guestbook"
	}`, applicationLink("https://argocd.example.com/"))
}

func TestApplicationLinkWithoutArgoCDURL(t *testing.T) {
	t.Parallel()

	exprs := NewExprs(testApplication(nil))

	applicationLink, ok := exprs["ApplicationLink"].(func(any) string)
	require.True(t, ok)

	require.Empty(t, applicationLink(""))
}

func testApplication(syncStatus map[string]any) *unstructured.Unstructured {
	status := map[string]any{
		"health": map[string]any{
			"status": "Healthy",
		},
	}

	if syncStatus != nil {
		status["sync"] = syncStatus
	}

	return &unstructured.Unstructured{
		Object: map[string]any{
			"metadata": map[string]any{
				"name": "guestbook",
			},
			"spec": map[string]any{
				"destination": map[string]any{
					"namespace": "guestbook",
				},
			},
			"status": status,
		},
	}
}

func TestCardOperationRevisionRegression(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		phase  string
		sync   map[string]any
		result map[string]any
		multi  bool
		want   string
		title  string
	}{
		{
			name:  "rollback running",
			phase: "Running",
			sync:  map[string]any{"revision": "old-commit"},
			want:  "old-commit", title: "Revision",
		},
		{
			name:   "rollback failed",
			phase:  "Failed",
			result: map[string]any{"revision": "old-commit"},
			want:   "old-commit", title: "Revision",
		},
		{
			name:  "operation error",
			phase: "Error",
			sync:  map[string]any{"revision": "old-commit"},
			want:  "old-commit", title: "Revision",
		},
		{
			name:   "resolved revision takes precedence",
			phase:  "Running",
			sync:   map[string]any{"revision": "requested"},
			result: map[string]any{"revision": "resolved"},
			want:   "resolved", title: "Revision",
		},
		{
			name:  "multi-source running",
			phase: "Running", multi: true,
			sync: map[string]any{
				"revisions": []any{"old-one", "old-two"},
			},
			want: "old-one, old-two", title: "Revisions",
		},
		{
			name:  "multi-source failed",
			phase: "Failed", multi: true,
			result: map[string]any{
				"revisions": []any{"old-one", "old-two"},
			},
			want: "old-one, old-two", title: "Revisions",
		},
		{
			name:  "successful sync preserves refresh revision",
			phase: "Succeeded",
			sync:  map[string]any{"revision": "old-commit"},
			want:  "latest-commit", title: "Revision",
		},
		{
			name:  "missing operation revision falls back",
			phase: "Running",
			want:  "latest-commit", title: "Revision",
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			syncStatus := map[string]any{
				"status":   "OutOfSync",
				"revision": "latest-commit",
			}

			if tt.multi {
				syncStatus = map[string]any{
					"status":    "OutOfSync",
					"revisions": []any{"latest-one", "latest-two"},
				}
			}

			app := testApplication(syncStatus)
			state := map[string]any{"phase": tt.phase}

			if tt.sync != nil {
				state["operation"] = map[string]any{
					"sync": tt.sync,
				}
			}
			if tt.result != nil {
				state["syncResult"] = tt.result
			}

			app.Object["status"].(map[string]any)["operationState"] = state

			output := NewExprs(app)["StatusCard"].(func(any) string)("")

			var card adaptiveCard
			require.NoError(t, json.Unmarshal([]byte(output), &card))
			require.Len(t, card.Body, 2)

			facts := card.Body[1].Facts
			require.NotEmpty(t, facts)

			revision := facts[len(facts)-1]
			require.Equal(t, tt.title, revision.Title)
			require.Equal(t, tt.want, revision.Value)
			require.Empty(t, card.Actions)
		})
	}
}

func TestCardMissingURLTemplate(t *testing.T) {
	t.Parallel()

	app := testApplication(map[string]any{
		"status":   "Synced",
		"revision": "abc123",
	})

	svc, err := templates.NewService(map[string]services.Notification{
		"app-status-card": {
			TeamsWorkflows: &services.TeamsWorkflowsNotification{
				AdaptiveCard: "{{ call .teams.StatusCard .context.argocdUrl }}",
			},
		},
	})
	require.NoError(t, err)

	cases := []struct {
		name    string
		context map[string]any
		link    bool
	}{
		{"missing", map[string]any{}, false},
		{"nil", map[string]any{"argocdUrl": nil}, false},
		{"empty", map[string]any{"argocdUrl": ""}, false},
		{"configured", map[string]any{
			"argocdUrl": "https://argocd.example.com",
		}, true},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			notification, err := svc.FormatNotification(
				map[string]any{
					"teams":   NewExprs(app),
					"context": tt.context,
				},
				"app-status-card",
			)
			require.NoError(t, err)
			require.NotNil(t, notification.TeamsWorkflows)

			var card adaptiveCard
			require.NoError(t, json.Unmarshal(
				[]byte(notification.TeamsWorkflows.AdaptiveCard), &card,
			))
			require.Equal(t, "AdaptiveCard", card.Type)
			require.Len(t, card.Body, 2)

			if tt.link {
				require.Len(t, card.Actions, 1)
				require.Equal(
					t,
					"https://argocd.example.com/applications/guestbook",
					card.Actions[0].URL,
				)
			} else {
				require.Empty(t, card.Actions)
			}
		})
	}
}

func TestFailedOperationHeaderPriority(t *testing.T) {
	t.Parallel()

	app := testApplication(map[string]any{
		"status":   "OutOfSync",
		"revision": "latest-commit",
	})
	status := app.Object["status"].(map[string]any)
	status["health"] = map[string]any{"status": "Degraded"}
	status["operationState"] = map[string]any{
		"phase": "Failed",
		"operation": map[string]any{
			"sync": map[string]any{"revision": "old-commit"},
		},
	}

	output := NewExprs(app)["StatusCard"].(func(any) string)("")
	var card adaptiveCard
	require.NoError(t, json.Unmarshal([]byte(output), &card))
	require.Equal(t, "❌ Sync failed", card.Body[0].Text)
}
