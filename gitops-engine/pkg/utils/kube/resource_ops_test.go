package kube

import (
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/kube/mocks"
	testingutils "github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/testing"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/tracing"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/cli-runtime/pkg/printers"
	"k8s.io/cli-runtime/pkg/resource"
	"k8s.io/client-go/kubernetes"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	"k8s.io/kubectl/pkg/cmd/apply"
	"k8s.io/kubectl/pkg/cmd/auth"
	"k8s.io/kubectl/pkg/cmd/create"
	"k8s.io/kubectl/pkg/cmd/replace"
	cmdutil "k8s.io/kubectl/pkg/cmd/util"
	"k8s.io/kubectl/pkg/validation"
)

func newTestKubectlResourceOperations(t *testing.T) (*kubectlResourceOperations, *mocks.KubectlOptionsRunner) {
	t.Helper()

	cmdMocks := mocks.NewKubectlOptionsRunner(t)

	k := &kubectlResourceOperations{
		config:        &rest.Config{},
		log:           logr.Discard(),
		tracer:        &tracing.NopTracer{},
		fact:          cmdutil.NewFactory(cmdutil.NewMatchVersionFlags(genericclioptions.NewConfigFlags(true))),
		optionsRunner: cmdMocks,
		getClientFunc: func() (kubernetes.Interface, error) {
			return kubefake.NewSimpleClientset(), nil
		},
		outputMode: outputModeLog,
	}
	return k, cmdMocks
}

func TestAuthReconcileWithMissingNamespace(t *testing.T) {
	t.Parallel()
	namespace := "test-ns"

	t.Run("Namespaced resources", func(t *testing.T) {
		t.Parallel()
		k, _ := newTestKubectlResourceOperations(t)

		role := testingutils.NewRole()
		role.SetNamespace(namespace)

		_, err := k.rbacReconcile(t.Context(), role, cmdutil.DryRunNone)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `namespaces "test-ns" not found`)

		roleBinding := testingutils.NewRoleBinding()
		roleBinding.SetNamespace(namespace)

		_, err = k.rbacReconcile(t.Context(), roleBinding, cmdutil.DryRunNone)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `namespaces "test-ns" not found`)
	})

	t.Run("Cluster-scoped resources", func(t *testing.T) {
		t.Parallel()
		k, cmdMocks := newTestKubectlResourceOperations(t)
		cmdMocks.On("AuthReconcile", mock.Anything).Return(nil).Twice()

		clusterRole := testingutils.NewClusterRole()
		clusterRole.SetNamespace(namespace)

		_, err := k.rbacReconcile(t.Context(), clusterRole, cmdutil.DryRunNone)
		require.NoError(t, err)

		clusterRoleBinding := testingutils.NewClusterRoleBinding()
		clusterRoleBinding.SetNamespace(namespace)

		_, err = k.rbacReconcile(t.Context(), clusterRoleBinding, cmdutil.DryRunNone)
		require.NoError(t, err)
	})
}

func TestAuthReconcileUsage(t *testing.T) {
	t.Parallel()
	// This test verifies that the rbacReconcile logic is correctly applied based on the operation type
	// and server-side apply setting.

	role := testingutils.NewRole()

	t.Run("CreateResource should not call auth reconcile", func(t *testing.T) {
		t.Parallel()
		k, cmdMocks := newTestKubectlResourceOperations(t)
		cmdMocks.On("Create", mock.Anything, mock.Anything, mock.Anything).Return(nil)

		_, err := k.CreateResource(t.Context(), role, cmdutil.DryRunNone, false)
		require.NoError(t, err)
		cmdMocks.AssertNotCalled(t, "AuthReconcile")
	})

	t.Run("ReplaceResource should not call auth reconcile", func(t *testing.T) {
		t.Parallel()
		k, cmdMocks := newTestKubectlResourceOperations(t)
		cmdMocks.On("Replace", mock.Anything, mock.Anything).Return(nil)

		_, err := k.ReplaceResource(t.Context(), role, cmdutil.DryRunNone, false)
		require.NoError(t, err)
		cmdMocks.AssertNotCalled(t, "AuthReconcile")
	})

	t.Run("ApplyResource should not call auth reconcile on server-side apply", func(t *testing.T) {
		t.Parallel()
		k, cmdMocks := newTestKubectlResourceOperations(t)
		cmdMocks.On("Apply", mock.Anything).Return(nil)

		ssa := true
		_, err := k.ApplyResource(t.Context(), role, cmdutil.DryRunNone, false, false, ssa, "")
		require.NoError(t, err)
		cmdMocks.AssertNotCalled(t, "AuthReconcile")
	})

	t.Run("ApplyResource should call auth reconcile on client-side apply", func(t *testing.T) {
		t.Parallel()
		k, cmdMocks := newTestKubectlResourceOperations(t)
		cmdMocks.On("Apply", mock.Anything).Return(nil)
		cmdMocks.On("AuthReconcile", mock.Anything).Return(nil)

		ssa := false
		_, err := k.ApplyResource(t.Context(), role, cmdutil.DryRunNone, false, false, ssa, "")
		require.NoError(t, err)
	})
}

func TestOutputModeLog(t *testing.T) {
	t.Parallel()
	// Test normal flow operations with outputModeLog

	t.Run("CreateResource with outputModeLog", func(t *testing.T) {
		t.Parallel()
		k, cmdMocks := newTestKubectlResourceOperations(t)
		cmdMocks.On("Create", mock.Anything, mock.Anything, mock.Anything).Return(nil)

		obj := testingutils.NewPod()
		_, err := k.CreateResource(t.Context(), obj, cmdutil.DryRunNone, false)
		require.NoError(t, err)
	})

	t.Run("ReplaceResource with outputModeLog", func(t *testing.T) {
		t.Parallel()
		k, cmdMocks := newTestKubectlResourceOperations(t)
		cmdMocks.On("Replace", mock.Anything, mock.Anything).Return(nil)

		obj := testingutils.NewPod()
		_, err := k.ReplaceResource(t.Context(), obj, cmdutil.DryRunNone, false)
		require.NoError(t, err)
	})

	t.Run("ApplyResource with outputModeLog and client-side apply", func(t *testing.T) {
		t.Parallel()
		k, cmdMocks := newTestKubectlResourceOperations(t)
		cmdMocks.On("Apply", mock.Anything).Return(nil)

		obj := testingutils.NewPod()
		_, err := k.ApplyResource(t.Context(), obj, cmdutil.DryRunNone, false, false, false, "test-manager")
		require.NoError(t, err)
	})

	t.Run("ApplyResource with outputModeLog and server-side apply", func(t *testing.T) {
		t.Parallel()
		k, cmdMocks := newTestKubectlResourceOperations(t)
		cmdMocks.On("Apply", mock.Anything).Return(nil)

		obj := testingutils.NewPod()
		_, err := k.ApplyResource(t.Context(), obj, cmdutil.DryRunNone, false, false, true, "test-manager")
		require.NoError(t, err)
	})
}

func TestOutputModeJSON(t *testing.T) {
	t.Parallel()
	// Test JSON output mode operations

	t.Run("CreateResource with outputModeJSON should fail", func(t *testing.T) {
		t.Parallel()
		k, _ := newTestKubectlResourceOperations(t)
		k.outputMode = outputModeJSON

		obj := testingutils.NewPod()
		_, err := k.CreateResource(t.Context(), obj, cmdutil.DryRunServer, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "CreateResource is not supported with JSON output mode")
	})

	t.Run("ReplaceResource with outputModeJSON should fail", func(t *testing.T) {
		t.Parallel()
		k, _ := newTestKubectlResourceOperations(t)
		k.outputMode = outputModeJSON

		obj := testingutils.NewPod()
		_, err := k.ReplaceResource(t.Context(), obj, cmdutil.DryRunServer, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "ReplaceResource is not supported with JSON output mode")
	})

	t.Run("ApplyResource with outputModeJSON without Dry run", func(t *testing.T) {
		t.Parallel()
		k, _ := newTestKubectlResourceOperations(t)
		k.outputMode = outputModeJSON

		obj := testingutils.NewPod()
		_, err := k.ApplyResource(t.Context(), obj, cmdutil.DryRunNone, false, false, true, "test-manager")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid dry run strategy used with JSON output")
	})

	t.Run("ApplyResource with outputModeJSON requires DryRunServer", func(t *testing.T) {
		t.Parallel()
		k, _ := newTestKubectlResourceOperations(t)
		k.outputMode = outputModeJSON

		obj := testingutils.NewPod()
		_, err := k.ApplyResource(t.Context(), obj, cmdutil.DryRunClient, false, false, true, "test-manager")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid dry run strategy used with JSON output")
	})

	t.Run("ApplyResource with outputModeJSON requires server-side apply", func(t *testing.T) {
		t.Parallel()
		k, _ := newTestKubectlResourceOperations(t)
		k.outputMode = outputModeJSON

		obj := testingutils.NewPod()
		_, err := k.ApplyResource(t.Context(), obj, cmdutil.DryRunServer, false, false, false, "test-manager")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid Apply strategy used with JSON output")
	})

	t.Run("ApplyResource with outputModeJSON return object", func(t *testing.T) {
		t.Parallel()
		obj := testingutils.NewPod()
		jsonObj, err := json.Marshal(obj)
		require.NoError(t, err)

		k, cmdMocks := newTestKubectlResourceOperations(t)
		k.outputMode = outputModeJSON
		cmdMocks.On("Apply", mock.Anything).Run(func(args mock.Arguments) {
			applyOpts := args[0].(*apply.ApplyOptions)
			_, err := applyOpts.Out.Write(jsonObj)
			require.NoError(t, err)
		}).Return(nil)

		result, err := k.ApplyResource(t.Context(), obj, cmdutil.DryRunServer, false, false, true, "test-manager")
		require.NoError(t, err)
		assert.JSONEq(t, string(jsonObj), result)
	})

	t.Run("ApplyResource with outputModeJSON with object and stderr returns object", func(t *testing.T) {
		t.Parallel()
		obj := testingutils.NewPod()
		jsonObj, err := json.Marshal(obj)
		require.NoError(t, err)

		k, cmdMocks := newTestKubectlResourceOperations(t)
		k.outputMode = outputModeJSON
		cmdMocks.On("Apply", mock.Anything).Run(func(args mock.Arguments) {
			applyOpts := args[0].(*apply.ApplyOptions)
			_, err := applyOpts.Out.Write(jsonObj)
			require.NoError(t, err)

			// add an stderr message that should not be returned in the result
			_, err = applyOpts.ErrOut.Write([]byte("error message"))
			require.NoError(t, err)
		}).Return(nil)

		result, err := k.ApplyResource(t.Context(), obj, cmdutil.DryRunServer, false, false, true, "test-manager")
		require.NoError(t, err)
		assert.JSONEq(t, string(jsonObj), result)
	})

	t.Run("ApplyResource with outputModeJSON without object with a stderr returns error", func(t *testing.T) {
		t.Parallel()
		obj := testingutils.NewPod()

		k, cmdMocks := newTestKubectlResourceOperations(t)
		k.outputMode = outputModeJSON
		cmdMocks.On("Apply", mock.Anything).Run(func(args mock.Arguments) {
			applyOpts := args[0].(*apply.ApplyOptions)

			_, err := applyOpts.ErrOut.Write([]byte("error message"))
			require.NoError(t, err)
		}).Return(nil)

		_, err := k.ApplyResource(t.Context(), obj, cmdutil.DryRunServer, false, false, true, "test-manager")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "error message")
	})
}

func TestApplyOptionsConfiguration(t *testing.T) {
	t.Parallel()
	// Test that newApplyOptions correctly configures all ApplyOptions fields
	t.Run("general options are correctly set", func(t *testing.T) {
		t.Parallel()
		testCases := []struct {
			name     string
			strategy cmdutil.DryRunStrategy
		}{
			{"DryRunNone", cmdutil.DryRunNone},
			{"DryRunClient", cmdutil.DryRunClient},
			{"DryRunServer", cmdutil.DryRunServer},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				k, cmdMocks := newTestKubectlResourceOperations(t)

				var capturedOpts *apply.ApplyOptions
				cmdMocks.On("Apply", mock.Anything).Run(func(args mock.Arguments) {
					capturedOpts = args[0].(*apply.ApplyOptions)
				}).Return(nil)

				obj := testingutils.NewPod()
				_, err := k.ApplyResource(t.Context(), obj, tc.strategy, false, false, false, "test-manager")
				require.NoError(t, err)

				assert.Equal(t, tc.strategy, capturedOpts.DryRunStrategy)
				assert.Equal(t, "test-manager", capturedOpts.FieldManager)
				assert.True(t, capturedOpts.Overwrite)
				if tc.strategy == cmdutil.DryRunClient {
					// workaround for https://github.com/kubernetes/kubernetes/issues/139538
					// in kubectl v1.36
					assert.False(t, capturedOpts.OpenAPIPatch)
				} else {
					assert.True(t, capturedOpts.OpenAPIPatch)
				}
				assert.False(t, capturedOpts.ServerSideApply)
				assert.False(t, capturedOpts.ForceConflicts)
			})
		}
	})

	t.Run("serverSideApply=true sets ServerSideApply=true and ForceConflicts=true", func(t *testing.T) {
		t.Parallel()
		testCases := []struct {
			name          string
			strategy      cmdutil.DryRunStrategy
			expectedError string
		}{
			{"DryRunNone", cmdutil.DryRunNone, ""},
			{"DryRunClient", cmdutil.DryRunClient, "error validating options: --dry-run=client doesn't work with --server-side"},
			{"DryRunServer", cmdutil.DryRunServer, ""},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				k, cmdMocks := newTestKubectlResourceOperations(t)

				var capturedOpts *apply.ApplyOptions
				if tc.expectedError == "" {
					cmdMocks.On("Apply", mock.Anything).Run(func(args mock.Arguments) {
						capturedOpts = args[0].(*apply.ApplyOptions)
					}).Return(nil)
				}

				ssa := true
				obj := testingutils.NewPod()
				_, err := k.ApplyResource(t.Context(), obj, tc.strategy, false, false, ssa, "test-manager")

				if tc.expectedError == "" {
					require.NoError(t, err)
					assert.True(t, capturedOpts.ServerSideApply)
					assert.True(t, capturedOpts.ForceConflicts)
				} else {
					require.Error(t, err)
					assert.Contains(t, err.Error(), tc.expectedError)
				}
			})
		}
	})

	t.Run("force=true sets DeleteOptions.ForceDeletion", func(t *testing.T) {
		t.Parallel()
		testCases := []struct {
			name     string
			strategy cmdutil.DryRunStrategy
		}{
			{"DryRunNone", cmdutil.DryRunNone},
			{"DryRunClient", cmdutil.DryRunClient},
			{"DryRunServer", cmdutil.DryRunServer},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				k, cmdMocks := newTestKubectlResourceOperations(t)

				var capturedOpts *apply.ApplyOptions
				cmdMocks.On("Apply", mock.Anything).Run(func(args mock.Arguments) {
					capturedOpts = args[0].(*apply.ApplyOptions)
				}).Return(nil)

				obj := testingutils.NewPod()
				_, err := k.ApplyResource(t.Context(), obj, cmdutil.DryRunNone, true, false, false, "")
				require.NoError(t, err)

				assert.True(t, capturedOpts.DeleteOptions.ForceDeletion)
			})
		}
	})

	t.Run("force=true with serverSideApply=true does not set DeleteOptions.ForceDeletion", func(t *testing.T) {
		t.Parallel()
		k, cmdMocks := newTestKubectlResourceOperations(t)

		var capturedOpts *apply.ApplyOptions
		cmdMocks.On("Apply", mock.Anything).Run(func(args mock.Arguments) {
			capturedOpts = args[0].(*apply.ApplyOptions)
		}).Return(nil)

		obj := testingutils.NewPod()
		_, err := k.ApplyResource(t.Context(), obj, cmdutil.DryRunNone, true, false, true, "test-manager")
		require.NoError(t, err)

		assert.True(t, capturedOpts.ServerSideApply)
		assert.True(t, capturedOpts.ForceConflicts)
		assert.False(t, capturedOpts.DeleteOptions.ForceDeletion)
	})

	t.Run("outputModeJSON returns JSONPrinter", func(t *testing.T) {
		t.Parallel()
		k, cmdMocks := newTestKubectlResourceOperations(t)
		k.outputMode = outputModeJSON

		var capturedOpts *apply.ApplyOptions
		cmdMocks.On("Apply", mock.Anything).Run(func(args mock.Arguments) {
			capturedOpts = args[0].(*apply.ApplyOptions)
		}).Return(nil)

		obj := testingutils.NewPod()
		_, err := k.ApplyResource(t.Context(), obj, cmdutil.DryRunServer, false, false, true, "test-manager")
		require.NoError(t, err)

		// Call ToPrinter and verify it returns a JSON printer
		printer, err := capturedOpts.ToPrinter("configured")
		require.NoError(t, err)
		assert.NotNil(t, printer)

		// Verify it's a JSONPrinter by checking the type
		_, isJSONPrinter := printer.(*printers.JSONPrinter)
		assert.True(t, isJSONPrinter, "Expected printer to be of type *printers.JSONPrinter")

		// Verify ShowManagedFields is set to true for JSON output
		assert.True(t, capturedOpts.PrintFlags.JSONYamlPrintFlags.ShowManagedFields)
	})
}

func TestCreateOptionsConfiguration(t *testing.T) {
	t.Parallel()
	// Test that newCreateOptions correctly configures all CreateOptions fields

	t.Run("general options are correctly set", func(t *testing.T) {
		t.Parallel()
		testCases := []struct {
			name     string
			strategy cmdutil.DryRunStrategy
			validate bool
		}{
			{"DryRunNone, novalidate", cmdutil.DryRunNone, false},
			{"DryRunClient, novalidate", cmdutil.DryRunClient, false},
			{"DryRunServer, novalidate", cmdutil.DryRunServer, false},
			{"DryRunNone, validate", cmdutil.DryRunNone, true},
			{"DryRunClient, validate", cmdutil.DryRunClient, true},
			{"DryRunServer, validate", cmdutil.DryRunServer, true},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				k, cmdMocks := newTestKubectlResourceOperations(t)

				var capturedOpts *create.CreateOptions
				cmdMocks.On("Create", mock.Anything, mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
					capturedOpts = args[0].(*create.CreateOptions)
				}).Return(nil)

				obj := testingutils.NewPod()
				_, err := k.CreateResource(t.Context(), obj, tc.strategy, tc.validate)
				require.NoError(t, err)

				assert.Equal(t, tc.strategy, capturedOpts.DryRunStrategy)
				assert.NotEmpty(t, capturedOpts.FilenameOptions.Filenames)
				assert.NotNil(t, capturedOpts.PrintObj)
				if tc.validate {
					assert.Equal(t, "Strict", capturedOpts.ValidationDirective)
				} else {
					assert.Equal(t, "Ignore", capturedOpts.ValidationDirective)
				}
			})
		}
	})
}

func TestReplaceOptionsConfiguration(t *testing.T) {
	t.Parallel()
	// Test that newReplaceOptions correctly configures all ReplaceOptions fields

	t.Run("general options are correctly set", func(t *testing.T) {
		t.Parallel()
		testCases := []struct {
			name     string
			strategy cmdutil.DryRunStrategy
		}{
			{"DryRunNone", cmdutil.DryRunNone},
			{"DryRunClient", cmdutil.DryRunClient},
			{"DryRunServer", cmdutil.DryRunServer},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				k, cmdMocks := newTestKubectlResourceOperations(t)

				var capturedOpts *replace.ReplaceOptions
				cmdMocks.On("Replace", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
					capturedOpts = args[0].(*replace.ReplaceOptions)
				}).Return(nil)

				obj := testingutils.NewPod()
				obj.SetNamespace("test-namespace")
				_, err := k.ReplaceResource(t.Context(), obj, tc.strategy, false)
				require.NoError(t, err)

				assert.Equal(t, tc.strategy, capturedOpts.DryRunStrategy)
				assert.False(t, capturedOpts.DeleteOptions.ForceDeletion)
				assert.NotEmpty(t, capturedOpts.DeleteOptions.Filenames)
				assert.Equal(t, "test-namespace", capturedOpts.Namespace)
				assert.NotNil(t, capturedOpts.PrintObj)
			})
		}
	})

	t.Run("force=true sets DeleteOptions.ForceDeletion correctly", func(t *testing.T) {
		t.Parallel()
		testCases := []struct {
			name     string
			strategy cmdutil.DryRunStrategy
			expected bool
		}{
			{"DryRunNone", cmdutil.DryRunNone, true},
			{"DryRunClient", cmdutil.DryRunClient, false},
			{"DryRunServer", cmdutil.DryRunServer, false},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				k, cmdMocks := newTestKubectlResourceOperations(t)

				var capturedOpts *replace.ReplaceOptions
				cmdMocks.On("Replace", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
					capturedOpts = args[0].(*replace.ReplaceOptions)
				}).Return(nil)

				obj := testingutils.NewPod()
				_, err := k.ReplaceResource(t.Context(), obj, tc.strategy, true)
				require.NoError(t, err)

				assert.Equal(t, tc.expected, capturedOpts.DeleteOptions.ForceDeletion)
			})
		}
	})
}

// TestRealKubectlOptionsRunner_AuthReconcile_PanicRecovery verifies that the
// recover() wrapper in realKubectlOptionsRunner.AuthReconcile converts a panic
// inside kubectl into a returned error instead of crashing the controller
// (see GitHub #28607).
func TestRealKubectlOptionsRunner_AuthReconcile_PanicRecovery(t *testing.T) {
	t.Parallel()
	runner := &realKubectlOptionsRunner{}
	// A nil *auth.ReconcileOptions panics at opts.RunReconcile() — the same
	// class of panic that occurs when the impersonated SA is forbidden.
	err := runner.AuthReconcile((*auth.ReconcileOptions)(nil))
	require.Error(t, err, "AuthReconcile must return an error rather than propagating the panic")
	assert.Contains(t, err.Error(), "error running kubectl auth reconcile")
}

type concurrentTestVisitor struct {
	info *resource.Info
	err  error
}

func (v concurrentTestVisitor) Visit(fn resource.VisitorFunc) error {
	errCh := make(chan error, 1)
	go func() {
		errCh <- fn(v.info, v.err)
	}()
	return <-errCh
}

func TestRealKubectlOptionsRunner_AuthReconcile_ConcurrentVisitorPanicRecovery(t *testing.T) {
	t.Parallel()
	runner := &realKubectlOptionsRunner{}
	opts := auth.NewReconcileOptions(genericclioptions.IOStreams{})
	opts.Visitor = concurrentTestVisitor{}

	err := runner.AuthReconcile(opts)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "error running kubectl auth reconcile")
}

func TestRealKubectlOptionsRunner_AuthReconcile_VisitorError(t *testing.T) {
	t.Parallel()
	runner := &realKubectlOptionsRunner{}
	expectedErr := errors.New("visit failed")
	opts := auth.NewReconcileOptions(genericclioptions.IOStreams{})
	opts.Visitor = concurrentTestVisitor{err: expectedErr}

	err := runner.AuthReconcile(opts)
	require.ErrorIs(t, err, expectedErr)
}

// countingFactory counts the validators it is asked for.
type countingFactory struct {
	cmdutil.Factory
	lock  sync.Mutex
	calls map[string]int
	err   error
}

func (f *countingFactory) Validator(validationDirective string) (validation.Schema, error) {
	f.lock.Lock()
	defer f.lock.Unlock()
	f.calls[validationDirective]++
	if f.err != nil {
		return nil, f.err
	}
	return validation.ConjunctiveSchema{validation.NullSchema{}}, nil
}

func TestValidatorIsSharedByTheObjectsOfASync(t *testing.T) {
	t.Parallel()
	k, _ := newTestKubectlResourceOperations(t)
	fact := &countingFactory{Factory: k.fact, calls: map[string]int{}}
	k.fact = fact

	// A sync applies its objects in parallel.
	directives := []string{metav1.FieldValidationStrict, metav1.FieldValidationIgnore}
	errs := make([]error, 20)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Go(func() {
			for _, directive := range directives {
				if _, err := k.validator(directive); err != nil {
					errs[i] = err
				}
			}
		})
	}
	wg.Wait()
	require.NoError(t, errors.Join(errs...))

	assert.Equal(t, map[string]int{metav1.FieldValidationStrict: 1, metav1.FieldValidationIgnore: 1}, fact.calls)
}

func TestValidatorErrorIsNotRemembered(t *testing.T) {
	t.Parallel()
	k, _ := newTestKubectlResourceOperations(t)
	fact := &countingFactory{Factory: k.fact, calls: map[string]int{}, err: errors.New("no connection")}
	k.fact = fact

	_, err := k.validator(metav1.FieldValidationStrict)
	require.EqualError(t, err, "no connection")

	fact.err = nil
	v, err := k.validator(metav1.FieldValidationStrict)
	require.NoError(t, err)
	assert.NotNil(t, v)
	assert.Equal(t, 2, fact.calls[metav1.FieldValidationStrict])
}

// busySchema fails a call that overlaps another.
type busySchema struct {
	busy atomic.Bool
}

func (s *busySchema) ValidateBytes([]byte) error {
	if !s.busy.CompareAndSwap(false, true) {
		return errors.New("called concurrently")
	}
	defer s.busy.Store(false)
	time.Sleep(time.Millisecond)
	return nil
}

func TestSerializedSchemaIsCalledByOneGoroutineAtATime(t *testing.T) {
	t.Parallel()
	schema := &serializedSchema{schema: &busySchema{}}

	errs := make([]error, 20)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Go(func() {
			errs[i] = schema.ValidateBytes(nil)
		})
	}
	wg.Wait()
	require.NoError(t, errors.Join(errs...))
}
