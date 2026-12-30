package test

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	"github.com/argoproj/argo-cd/v3/test/fixture/test"
	argoexec "github.com/argoproj/argo-cd/v3/util/exec"
)

func TestKustomizeVersion(t *testing.T) {
	t.Parallel()
	test.CIOnly(t)
	out, err := argoexec.RunCommand("kustomize", argoexec.CmdOpts{}, "version")
	require.NoError(t, err)
	assert.Contains(t, out, "v5.", "kustomize should be version 5")
}

// TestBuildManifests makes sure we are consistent in naming, and all kustomization.yamls are buildable
func TestBuildManifests(t *testing.T) {
	t.Parallel()
	err := filepath.Walk("../manifests", func(path string, _ os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		switch filepath.Base(path) {
		case "kustomization.yaml":
			// noop
		case "Kustomization", "kustomization.yml":
			// These are valid, but we want to be consistent with filenames
			return fmt.Errorf("Please name file 'kustomization.yaml' instead of '%s'", filepath.Base(path))
		case "Kustomize", "kustomize.yaml", "kustomize.yml":
			// These are not even valid kustomization filenames but sometimes get mistaken for them
			return fmt.Errorf("'%s' is not a valid kustomize name", filepath.Base(path))
		default:
			return nil
		}
		dirName := filepath.Dir(path)
		_, err = argoexec.RunCommand("kustomize", argoexec.CmdOpts{}, "build", dirName)
		return err
	})
	require.NoError(t, err)
}

// haInstallManifests are the generated manifests that users apply to install Argo CD in HA mode.
var haInstallManifests = []string{
	"install.yaml",
	"install-with-hydrator.yaml",
	"namespace-install.yaml",
	"namespace-install-with-hydrator.yaml",
}

// loadHAResource decodes the resource with the given kind and name from a generated HA install manifest into obj.
func loadHAResource(t *testing.T, manifest, kind, name string, obj any) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "manifests", "ha", manifest))
	require.NoError(t, err)
	for doc := range bytes.SplitSeq(data, []byte("\n---\n")) {
		// Skip documents that do not mention the resource, because decoding the CRDs is slow.
		if !bytes.Contains(doc, []byte("name: "+name)) {
			continue
		}
		var meta metav1.PartialObjectMetadata
		require.NoError(t, yaml.Unmarshal(doc, &meta))
		if meta.Kind == kind && meta.Name == name {
			require.NoError(t, yaml.Unmarshal(doc, obj))
			return
		}
	}
	require.Failf(t, "resource not found", "%s %s is not in %s", kind, name, manifest)
}

var bindRegex = regexp.MustCompile(`(?m)^[ \t]*bind[ \t]+(.*?)[ \t]*$`)

// binds returns the arguments of every bind directive in a Redis, Sentinel or HAProxy config.
func binds(config string) []string {
	var res []string
	for _, match := range bindRegex.FindAllStringSubmatch(config, -1) {
		res = append(res, match[1])
	}
	return res
}

// TestRedisHABinds makes sure Redis and Sentinel accept IPv6 connections, and that the IPv6 address is optional ("-")
// so that they still start on nodes where IPv6 is disabled.
func TestRedisHABinds(t *testing.T) {
	t.Parallel()
	for _, manifest := range haInstallManifests {
		t.Run(manifest, func(t *testing.T) {
			t.Parallel()
			var cm corev1.ConfigMap
			loadHAResource(t, manifest, "ConfigMap", "argocd-redis-ha-configmap", &cm)
			assert.Equal(t, []string{"* -::*"}, binds(cm.Data["redis.conf"]))
			assert.Equal(t, []string{"* -::*"}, binds(cm.Data["sentinel.conf"]))
		})
	}
}

// TestRedisHAProxyConfigInit runs the config-init container of the HAProxy Deployment and checks the config it writes.
// HAProxy must listen on IPv6 when the pod has an IPv6 address, otherwise its probes fail on IPv6-only clusters. It must
// not do so when the pod only has an IPv4 address, because HAProxy does not start if it cannot bind to [::] on a node
// where IPv6 is disabled.
func TestRedisHAProxyConfigInit(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("the init scripts rely on the GNU and BusyBox syntax of sed -i")
	}

	ipv4Binds := []string{":8888", ":6379", ":9101"}
	ipv6Binds := []string{"[::]:8888 v4v6", "[::]:6379 v4v6", "[::]:9101 v4v6"}
	testCases := []struct {
		name string
		// podIPs are the IPs of the pod, starting with the primary IP
		podIPs []string
		// announceIPs are the addresses of the argocd-redis-ha-announce-<index> services
		announceIPs []string
		// customize changes the haproxy.cfg from the manifest, as a user's kustomize overlay could
		customize     func(config string) string
		expectedBinds []string
	}{
		{
			name:          "IPv4-only pod",
			podIPs:        []string{"10.244.1.7"},
			announceIPs:   []string{"10.96.0.10", "10.96.0.11", "10.96.0.12"},
			expectedBinds: ipv4Binds,
		},
		{
			name:          "IPv6-only pod",
			podIPs:        []string{"fd00:10:244:1::7"},
			announceIPs:   []string{"fd00:10:96::a", "fd00:10:96::b", "fd00:10:96::c"},
			expectedBinds: ipv6Binds,
		},
		{
			name:          "dual-stack pod with a primary IPv4 address",
			podIPs:        []string{"10.244.4.11", "fd00:10:244:4::b"},
			announceIPs:   []string{"10.96.0.20", "10.96.0.21", "10.96.0.22"},
			expectedBinds: ipv6Binds,
		},
		{
			name:          "dual-stack pod with a primary IPv6 address",
			podIPs:        []string{"fd00:10:244:5::c", "10.244.5.12"},
			announceIPs:   []string{"fd00:10:96::2a", "fd00:10:96::2b", "fd00:10:96::2c"},
			expectedBinds: ipv6Binds,
		},
		{
			name:        "IPv6-only pod and binds that are already IPv6",
			podIPs:      []string{"fd00:10:244:2::8"},
			announceIPs: []string{"fd00:10:96::1a", "fd00:10:96::1b", "fd00:10:96::1c"},
			customize: func(config string) string {
				return regexp.MustCompile(`bind :(\d+)`).ReplaceAllString(config, "bind [::]:$1 v4v6")
			},
			expectedBinds: ipv6Binds,
		},
	}

	for _, manifest := range haInstallManifests {
		t.Run(manifest, func(t *testing.T) {
			t.Parallel()
			var cm corev1.ConfigMap
			loadHAResource(t, manifest, "ConfigMap", "argocd-redis-ha-configmap", &cm)
			var deployment appsv1.Deployment
			loadHAResource(t, manifest, "Deployment", "argocd-redis-ha-haproxy", &deployment)
			initContainers := deployment.Spec.Template.Spec.InitContainers
			i := slices.IndexFunc(initContainers, func(c corev1.Container) bool { return c.Name == "config-init" })
			require.NotEqual(t, -1, i, "config-init container not found")

			for _, tc := range testCases {
				t.Run(tc.name, func(t *testing.T) {
					t.Parallel()
					config := cm.Data["haproxy.cfg"]
					if tc.customize != nil {
						config = tc.customize(config)
					}

					actual, err := runHAProxyConfigInit(t, initContainers[i], config, cm.Data["haproxy_init.sh"], tc.podIPs, tc.announceIPs)
					require.NoError(t, err)

					assert.Equal(t, tc.expectedBinds, binds(actual))
					// Everything except the binds is the config from the manifest with the announce addresses filled in.
					expected := config
					for i, ip := range tc.announceIPs {
						expected = strings.ReplaceAll(expected, fmt.Sprintf("REPLACE_ANNOUNCE%d", i), ip)
					}
					assert.Equal(t, bindRegex.ReplaceAllString(expected, "bind"), bindRegex.ReplaceAllString(actual, "bind"))
				})
			}

			// HAProxy must not start with a config in which the announce addresses are missing.
			t.Run("announce services cannot be resolved", func(t *testing.T) {
				t.Parallel()
				_, err := runHAProxyConfigInit(t, initContainers[i], cm.Data["haproxy.cfg"], cm.Data["haproxy_init.sh"], []string{"10.244.3.9"}, nil)
				require.ErrorContains(t, err, "Could not resolve the announce address for argocd-redis-ha-announce-0")
			})
		})
	}
}

// runHAProxyConfigInit runs the command of the config-init container against temporary directories instead of its volume
// mounts, and returns the haproxy.cfg it writes. If the command fails, the error contains its output.
func runHAProxyConfigInit(t *testing.T, container corev1.Container, config, initScript string, podIPs, announceIPs []string) (string, error) {
	t.Helper()
	dir := t.TempDir()
	readonlyDir, dataDir, binDir := filepath.Join(dir, "readonly"), filepath.Join(dir, "data"), filepath.Join(dir, "bin")
	for _, d := range []string{readonlyDir, dataDir, binDir} {
		require.NoError(t, os.Mkdir(d, 0o755))
	}
	mounts := strings.NewReplacer("/readonly/", readonlyDir+"/", "/data/", dataDir+"/")

	require.NoError(t, os.WriteFile(filepath.Join(readonlyDir, "haproxy.cfg"), []byte(config), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(readonlyDir, "haproxy_init.sh"), []byte(mounts.Replace(initScript)), 0o644))

	// The init script resolves the announce services with "getent hosts <service>".
	var getent strings.Builder
	getent.WriteString("#!/bin/sh\ncase \"$2\" in\n")
	for i, ip := range announceIPs {
		fmt.Fprintf(&getent, "argocd-redis-ha-announce-%d) echo \"%s  $2\" ;;\n", i, ip)
	}
	getent.WriteString("*) exit 2 ;;\nesac\n")
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "getent"), []byte(getent.String()), 0o755))
	// The init script sleeps between attempts to resolve a service.
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "sleep"), []byte("#!/bin/sh\n"), 0o755))

	var args []string
	for _, arg := range slices.Concat(container.Command, container.Args) {
		args = append(args, mounts.Replace(arg))
	}
	cmd := exec.CommandContext(t.Context(), args[0], args[1:]...)
	cmd.Env = []string{"PATH=" + binDir + string(os.PathListSeparator) + os.Getenv("PATH")}
	for _, env := range container.Env {
		if env.ValueFrom != nil && env.ValueFrom.FieldRef != nil && env.ValueFrom.FieldRef.FieldPath == "status.podIPs" {
			cmd.Env = append(cmd.Env, env.Name+"="+strings.Join(podIPs, ","))
		}
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("config-init failed: %w: %s", err, out)
	}

	actual, err := os.ReadFile(filepath.Join(dataDir, "haproxy.cfg"))
	require.NoError(t, err)
	return string(actual), nil
}
