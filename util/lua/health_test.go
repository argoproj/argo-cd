package lua

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/health"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

type TestStructure struct {
	Tests []IndividualTest `yaml:"tests"`
}

type IndividualTest struct {
	InputPath    string               `yaml:"inputPath"`
	HealthStatus *health.HealthStatus `yaml:"healthStatus"`
}

func getObj(t *testing.T, path string) *unstructured.Unstructured {
	t.Helper()
	yamlBytes, err := os.ReadFile(path)
	require.NoError(t, err)
	obj := make(map[string]any)
	err = yaml.Unmarshal(yamlBytes, &obj)
	require.NoError(t, err)

	return &unstructured.Unstructured{Object: obj}
}

func TestLuaHealthScript(t *testing.T) {
	err := filepath.Walk("../../resource_customizations", func(path string, _ os.FileInfo, err error) error {
		if !strings.Contains(path, "health.lua") {
			return nil
		}
		require.NoError(t, err)
		dir := filepath.Dir(path)
		yamlBytes, err := os.ReadFile(dir + "/health_test.yaml")
		require.NoError(t, err)
		var resourceTest TestStructure
		err = yaml.Unmarshal(yamlBytes, &resourceTest)
		require.NoError(t, err)
		for i := range resourceTest.Tests {
			test := resourceTest.Tests[i]
			t.Run(filepath.Join(strings.TrimPrefix(dir, "../../resource_customizations/"), test.InputPath), func(t *testing.T) {
				vm := VM{
					UseOpenLibs: true,
				}
				obj := getObj(t, filepath.Join(dir, test.InputPath))
				script, _, err := vm.GetHealthScript(obj)
				require.NoError(t, err)
				result, err := vm.ExecuteHealthLua(obj, script)
				require.NoError(t, err)
				assert.Equal(t, test.HealthStatus, result)
			})
		}
		return nil
	})
	assert.NoError(t, err)
}

// Health scripts that still fail on a resource with no status. Fix the script and remove it from this list; don't add to it.
var knownHealthScriptsFailingWithoutStatus = map[string]bool{
	"apiextensions.k8s.io/CustomResourceDefinition": true,
	"apps.kruise.io/AdvancedCronJob":                true,
	"core.humio.com/HumioCluster":                   true,
	"lifecycle.keptn.sh/KeptnAppVersion":            true,
	"lifecycle.keptn.sh/KeptnEvaluation":            true,
	"lifecycle.keptn.sh/KeptnTask":                  true,
	"lifecycle.keptn.sh/KeptnWorkloadInstance":      true,
	"lifecycle.keptn.sh/KeptnWorkloadVersion":       true,
	"metrics.keptn.sh/Analysis":                     true,
	"metrics.keptn.sh/KeptnMetric":                  true,
	"postgresql.cnpg.io/Cluster":                    true,
	"rollouts.kruise.io/Rollout":                    true,
}

// A resource that was just created has no status yet. Every health script must handle that instead of failing.
func TestLuaHealthScriptWithoutStatus(t *testing.T) {
	err := filepath.Walk("../../resource_customizations", func(path string, _ os.FileInfo, err error) error {
		if !strings.Contains(path, "health.lua") {
			return nil
		}
		require.NoError(t, err)
		dir := filepath.Dir(path)
		yamlBytes, err := os.ReadFile(dir + "/health_test.yaml")
		require.NoError(t, err)
		var resourceTest TestStructure
		require.NoError(t, yaml.Unmarshal(yamlBytes, &resourceTest))
		require.NotEmpty(t, resourceTest.Tests)
		name := strings.TrimPrefix(dir, "../../resource_customizations/")
		t.Run(name, func(t *testing.T) {
			vm := VM{UseOpenLibs: true}
			obj := getObj(t, filepath.Join(dir, resourceTest.Tests[0].InputPath))
			unstructured.RemoveNestedField(obj.Object, "status")
			script, _, err := vm.GetHealthScript(obj)
			require.NoError(t, err)
			_, err = vm.ExecuteHealthLua(obj, script)
			if knownHealthScriptsFailingWithoutStatus[name] {
				assert.Error(t, err, "%s now handles a missing status; remove it from knownHealthScriptsFailingWithoutStatus", name)
				return
			}
			assert.NoError(t, err)
		})
		return nil
	})
	assert.NoError(t, err)
}
