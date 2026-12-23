package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/kube-openapi/pkg/common"
	"k8s.io/kube-openapi/pkg/validation/spec"
)

func TestDocument(t *testing.T) {
	schemas, err := collect(definitions(), roots)
	require.NoError(t, err)
	require.NoError(t, addEnums(schemas, enums))

	assert.Contains(t, schemas, "ObjectMeta", "Kubernetes types are included")
	assert.Contains(t, schemas["SyncStatus"].Properties["status"].Enum, "OutOfSync")
	assert.Contains(t, schemas["ApplicationStatus"].Properties["sourceTypes"].Items.Schema.Enum, "Helm")
	// openapi-typescript makes fields with a default required. openapi-gen sets one if the API always sends the field.
	assert.NotNil(t, schemas["ApplicationStatus"].Properties["health"].Default)
	assert.Nil(t, schemas["ApplicationStatus"].Properties["history"].Default)
}

func TestCollect(t *testing.T) {
	t.Run("missing definition", func(t *testing.T) {
		_, err := collect(map[string]common.OpenAPIDefinition{modelName(apiPackage + "A"): {Dependencies: []string{"x.B"}}}, []string{"A"})
		require.ErrorContains(t, err, "no OpenAPI definition for x.B")
	})
	t.Run("same short name", func(t *testing.T) {
		_, err := collect(map[string]common.OpenAPIDefinition{modelName(apiPackage + "A"): {Dependencies: []string{"x.A"}}, "x.A": {}}, []string{"A"})
		require.ErrorContains(t, err, "have the same short name")
	})
}

func TestAddEnums(t *testing.T) {
	schemas := func(property spec.Schema) map[string]spec.Schema {
		return map[string]spec.Schema{"A": {SchemaProps: spec.SchemaProps{Properties: map[string]spec.Schema{"b": property}}}}
	}
	t.Run("missing field", func(t *testing.T) {
		require.ErrorContains(t, addEnums(schemas(spec.Schema{}), map[string][]any{"A.c": {"x"}}), "A.c, which does not exist")
	})
	t.Run("field that has values already", func(t *testing.T) {
		marked := spec.Schema{Enum: []any{"x"}}
		require.ErrorContains(t, addEnums(schemas(marked), map[string][]any{"A.b": {"x"}}), "remove its entry")
	})
}
