package oci

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	keysync "github.com/argoproj/pkg/v2/sync"
	"github.com/opencontainers/go-digest"
	imagev1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/content/memory"
	"oras.land/oras-go/v2/errdef"
	"oras.land/oras-go/v2/registry/remote/errcode"

	utilcache "github.com/argoproj/argo-cd/v3/util/cache"
	utilio "github.com/argoproj/argo-cd/v3/util/io"
	"github.com/argoproj/argo-cd/v3/util/io/files"
)

type layerConf struct {
	desc  imagev1.Descriptor
	bytes []byte
}

func generateManifest(t *testing.T, store *memory.Store, layerDescs ...layerConf) string {
	t.Helper()
	return generateManifestWithConfig(t, store, imagev1.MediaTypeImageConfig, layerDescs...)
}

func generateManifestWithConfig(t *testing.T, store *memory.Store, configMediaType string, layerDescs ...layerConf) string {
	t.Helper()
	configBlob := []byte("Hello config")
	configDesc := content.NewDescriptorFromBytes(configMediaType, configBlob)

	var layers []imagev1.Descriptor

	for _, layer := range layerDescs {
		layers = append(layers, layer.desc)
	}

	manifestBlob, err := json.Marshal(imagev1.Manifest{
		Config:        configDesc,
		Layers:        layers,
		SchemaVersion: 2,
	})
	require.NoError(t, err)
	manifestDesc := content.NewDescriptorFromBytes(imagev1.MediaTypeImageManifest, manifestBlob)

	for _, layer := range layerDescs {
		require.NoError(t, store.Push(t.Context(), layer.desc, bytes.NewReader(layer.bytes)))
	}

	require.NoError(t, store.Push(t.Context(), configDesc, bytes.NewReader(configBlob)))
	require.NoError(t, store.Push(t.Context(), manifestDesc, bytes.NewReader(manifestBlob)))
	require.NoError(t, store.Tag(t.Context(), manifestDesc, manifestDesc.Digest.String()))

	return manifestDesc.Digest.String()
}

func createGzippedTarWithContent(t *testing.T, filename, content string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)

	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name: filename,
		Mode: 0o644,
		Size: int64(len(content)),
	}))
	_, err := tw.Write([]byte(content))
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	require.NoError(t, gzw.Close())

	return buf.Bytes()
}

func addFileToDirectory(t *testing.T, dir, filename, content string) {
	t.Helper()

	filePath := filepath.Join(dir, filename)
	err := os.WriteFile(filePath, []byte(content), 0o644)
	require.NoError(t, err)
}

type observingOCIKeyLock struct {
	keysync.KeyLock
	beforeLock func(string)
	afterLock  func(string)
}

func (l observingOCIKeyLock) Lock(key string) {
	if l.beforeLock != nil {
		l.beforeLock(key)
	}
	l.KeyLock.Lock(key)
	if l.afterLock != nil {
		l.afterLock(key)
	}
}

func Test_nativeOCIClient_CleanCacheWaitsForExtraction(t *testing.T) {
	store := memory.New()
	layer := createGzippedTarWithContent(t, "deployment.yaml", "some content")
	revision := generateManifest(t, store, layerConf{content.NewDescriptorFromBytes(imagev1.MediaTypeImageLayerGzip, layer), layer})
	cachePaths := utilio.NewRandomizedTempPaths(t.TempDir())
	lock := keysync.NewKeyLock()
	extractionLocked := make(chan string)
	resumeExtraction := make(chan struct{})
	releaseExtraction := sync.OnceFunc(func() { close(resumeExtraction) })
	cleanupLockAttempt := make(chan string)
	const repoURL = "oci://example.com/manifests"

	reader := newClientWithLock(repoURL, observingOCIKeyLock{
		KeyLock: lock,
		afterLock: func(key string) {
			extractionLocked <- key
			<-resumeExtraction
		},
	}, store, nil, nil, nil, []string{imagev1.MediaTypeImageLayerGzip},
		WithImagePaths(cachePaths), WithManifestMaxExtractedSize(1000), WithEventHandlers(fakeEventHandlers(t, repoURL)))
	cleaner := &nativeOCIClient{
		repoURL: repoURL,
		repoLock: observingOCIKeyLock{
			KeyLock:    lock,
			beforeLock: func(key string) { cleanupLockAttempt <- key },
		},
		repoCachePaths: cachePaths,
	}
	cachePath, err := cleaner.getCachedPath(revision)
	require.NoError(t, err)
	require.NoError(t, saveCompressedImageToPath(t.Context(), revision, store, cachePath))

	extracted := make(chan error, 1)
	go func() {
		_, closer, err := reader.Extract(t.Context(), revision)
		if err == nil {
			err = closer.Close()
		}
		extracted <- err
	}()
	t.Cleanup(func() {
		releaseExtraction()
		assert.NoError(t, <-extracted)
	})
	require.Equal(t, cachePath, <-extractionLocked)

	cleaned := make(chan error, 1)
	go func() { cleaned <- cleaner.CleanCache(revision) }()
	select {
	case key := <-cleanupLockAttempt:
		require.Equal(t, cachePath, key)
		require.FileExists(t, cachePath)
	case err := <-cleaned:
		require.NoError(t, err)
		t.Fatal("cache cleanup completed while extraction still held the archive lock")
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for cache cleanup to attempt the lock")
	}

	releaseExtraction()
	require.NoError(t, <-cleaned)
	require.NoFileExists(t, cachePath)
}

func Test_nativeOCIClient_Extract(t *testing.T) {
	cacheDir := utilio.NewRandomizedTempPaths(t.TempDir())

	type fields struct {
		repoURL           string
		tagsFunc          func(context.Context, string) (tags []string, err error)
		allowedMediaTypes []string
	}
	type args struct {
		manifestMaxExtractedSize        int64
		disableManifestMaxExtractedSize bool
		digestFunc                      func(*memory.Store) string
		postValidationFunc              func(string, string, Client, fields, args)
	}
	tests := []struct {
		name          string
		fields        fields
		args          args
		expectedError error
	}{
		{
			name: "extraction fails due to size limit",
			fields: fields{
				allowedMediaTypes: []string{imagev1.MediaTypeImageLayerGzip},
			},
			args: args{
				digestFunc: func(store *memory.Store) string {
					layerBlob := createGzippedTarWithContent(t, "some-path", "some content")
					return generateManifest(t, store, layerConf{content.NewDescriptorFromBytes(imagev1.MediaTypeImageLayerGzip, layerBlob), layerBlob})
				},
				manifestMaxExtractedSize:        10,
				disableManifestMaxExtractedSize: false,
			},
			expectedError: errors.New(`cannot extract contents of oci image with revision {{digest}}: failed to perform "Push" on destination: could not decompress layer: error while iterating on tar reader: unexpected EOF`),
		},
		{
			name: "extraction fails due to multiple content layers",
			fields: fields{
				allowedMediaTypes: []string{imagev1.MediaTypeImageLayerGzip},
			},
			args: args{
				digestFunc: func(store *memory.Store) string {
					layerBlob := createGzippedTarWithContent(t, "some-path", "some content")
					otherLayerBlob := createGzippedTarWithContent(t, "some-other-path", "some other content")
					return generateManifest(t, store, layerConf{content.NewDescriptorFromBytes(imagev1.MediaTypeImageLayerGzip, layerBlob), layerBlob}, layerConf{content.NewDescriptorFromBytes(imagev1.MediaTypeImageLayerGzip, otherLayerBlob), otherLayerBlob})
				},
				manifestMaxExtractedSize:        1000,
				disableManifestMaxExtractedSize: false,
			},
			expectedError: errors.New("expected only a single oci content layer, got 2"),
		},
		{
			name: "extraction with multiple layers, but just a single content layer",
			fields: fields{
				allowedMediaTypes: []string{imagev1.MediaTypeImageLayerGzip},
			},
			args: args{
				digestFunc: func(store *memory.Store) string {
					layerBlob := createGzippedTarWithContent(t, "some-path", "some content")
					return generateManifest(t, store, layerConf{content.NewDescriptorFromBytes(imagev1.MediaTypeImageLayerGzip, layerBlob), layerBlob}, layerConf{content.NewDescriptorFromBytes("application/vnd.cncf.helm.chart.provenance.v1.prov", []byte{}), []byte{}})
				},
				manifestMaxExtractedSize:        1000,
				disableManifestMaxExtractedSize: false,
			},
		},
		{
			name: "extraction fails due to invalid media type",
			fields: fields{
				allowedMediaTypes: []string{"application/vnd.different.media.type"},
			},
			args: args{
				digestFunc: func(store *memory.Store) string {
					layerBlob := "Hello layer"
					return generateManifest(t, store, layerConf{content.NewDescriptorFromBytes(imagev1.MediaTypeImageLayerGzip, []byte(layerBlob)), []byte(layerBlob)})
				},
				manifestMaxExtractedSize:        1000,
				disableManifestMaxExtractedSize: false,
			},
			expectedError: errors.New("oci layer media type application/vnd.oci.image.layer.v1.tar+gzip is not in the list of allowed media types"),
		},
		{
			name: "extraction fails due to non-existent digest",
			fields: fields{
				allowedMediaTypes: []string{"application/vnd.cncf.helm.chart.content.v1.tar+gzip"},
			},
			args: args{
				digestFunc: func(_ *memory.Store) string {
					return "sha256:nonexistentdigest"
				},
				manifestMaxExtractedSize:        1000,
				disableManifestMaxExtractedSize: false,
			},
			expectedError: errors.New("error resolving oci manifest for digest sha256:nonexistentdigest: sha256:nonexistentdigest: not found"),
		},
		{
			name: "extraction with helm chart",
			fields: fields{
				allowedMediaTypes: []string{"application/vnd.cncf.helm.chart.content.v1.tar+gzip"},
			},
			args: args{
				digestFunc: func(store *memory.Store) string {
					chartDir := t.TempDir()
					chartName := "mychart"

					parent := filepath.Join(chartDir, "parent")
					require.NoError(t, os.Mkdir(parent, 0o755))

					chartPath := filepath.Join(parent, chartName)
					require.NoError(t, os.Mkdir(chartPath, 0o755))

					addFileToDirectory(t, chartPath, "Chart.yaml", "some content")

					temp, err := os.CreateTemp(t.TempDir(), "")
					require.NoError(t, err)
					defer temp.Close()
					_, err = files.Tgz(parent, nil, nil, temp)
					require.NoError(t, err)
					_, err = temp.Seek(0, io.SeekStart)
					require.NoError(t, err)
					all, err := io.ReadAll(temp)

					require.NoError(t, err)

					return generateManifest(t, store, layerConf{content.NewDescriptorFromBytes("application/vnd.cncf.helm.chart.content.v1.tar+gzip", all), all})
				},
				postValidationFunc: func(_, path string, _ Client, _ fields, _ args) {
					tempDir, err := files.CreateTempDir(os.TempDir())
					defer os.RemoveAll(tempDir)
					require.NoError(t, err)
					chartDir, err := os.ReadDir(path)
					require.NoError(t, err)
					require.Len(t, chartDir, 1)
					require.Equal(t, "Chart.yaml", chartDir[0].Name())
					chartYaml, err := os.Open(filepath.Join(path, chartDir[0].Name()))
					require.NoError(t, err)
					contents, err := io.ReadAll(chartYaml)
					require.NoError(t, err)
					require.Equal(t, "some content", string(contents))
				},
				manifestMaxExtractedSize:        10000,
				disableManifestMaxExtractedSize: false,
			},
		},
		{
			name: "extraction with standard gzip layer",
			fields: fields{
				allowedMediaTypes: []string{imagev1.MediaTypeImageLayerGzip},
			},
			args: args{
				digestFunc: func(store *memory.Store) string {
					layerBlob := createGzippedTarWithContent(t, "foo.yaml", "some content")
					return generateManifest(t, store, layerConf{content.NewDescriptorFromBytes(imagev1.MediaTypeImageLayerGzip, layerBlob), layerBlob})
				},
				postValidationFunc: func(_, path string, _ Client, _ fields, _ args) {
					manifestDir, err := os.ReadDir(path)
					require.NoError(t, err)
					require.Len(t, manifestDir, 1)
					require.Equal(t, "foo.yaml", manifestDir[0].Name())
					f, err := os.Open(filepath.Join(path, manifestDir[0].Name()))
					require.NoError(t, err)
					contents, err := io.ReadAll(f)
					require.NoError(t, err)
					require.Equal(t, "some content", string(contents))
				},
				manifestMaxExtractedSize:        1000,
				disableManifestMaxExtractedSize: false,
			},
		},
		{
			name: "extraction with docker rootfs tar.gzip layer",
			fields: fields{
				allowedMediaTypes: []string{"application/vnd.docker.image.rootfs.diff.tar.gzip"},
			},
			args: args{
				digestFunc: func(store *memory.Store) string {
					layerBlob := createGzippedTarWithContent(t, "foo.yaml", "some content")
					return generateManifest(t, store, layerConf{content.NewDescriptorFromBytes("application/vnd.docker.image.rootfs.diff.tar.gzip", layerBlob), layerBlob})
				},
				postValidationFunc: func(_, path string, _ Client, _ fields, _ args) {
					manifestDir, err := os.ReadDir(path)
					require.NoError(t, err)
					require.Len(t, manifestDir, 1)
					require.Equal(t, "foo.yaml", manifestDir[0].Name())
					f, err := os.Open(filepath.Join(path, manifestDir[0].Name()))
					require.NoError(t, err)
					contents, err := io.ReadAll(f)
					require.NoError(t, err)
					require.Equal(t, "some content", string(contents))
				},
				manifestMaxExtractedSize:        1000,
				disableManifestMaxExtractedSize: false,
			},
		},
		{
			name: "extraction with standard gzip layer using cache",
			fields: fields{
				allowedMediaTypes: []string{imagev1.MediaTypeImageLayerGzip},
			},
			args: args{
				digestFunc: func(store *memory.Store) string {
					layerBlob := createGzippedTarWithContent(t, "foo.yaml", "some content")
					return generateManifest(t, store, layerConf{content.NewDescriptorFromBytes(imagev1.MediaTypeImageLayerGzip, layerBlob), layerBlob})
				},
				manifestMaxExtractedSize:        1000,
				disableManifestMaxExtractedSize: false,
				postValidationFunc: func(sha string, _ string, _ Client, fields fields, args args) {
					store := memory.New()
					c := newClientWithLock(fields.repoURL, globalLock, store, fields.tagsFunc, func(_ context.Context) error {
						return nil
					}, nil, fields.allowedMediaTypes,
						WithImagePaths(cacheDir),
						WithManifestMaxExtractedSize(args.manifestMaxExtractedSize),
						WithDisableManifestMaxExtractedSize(args.disableManifestMaxExtractedSize),
						WithEventHandlers(fakeEventHandlers(t, fields.repoURL)))
					_, gotCloser, err := c.Extract(t.Context(), sha)
					require.NoError(t, err)
					require.NoError(t, gotCloser.Close())
				},
			},
		},
		{
			name: "helm chart with multiple layers (provenance + chart content) should succeed",
			fields: fields{
				allowedMediaTypes: []string{"application/vnd.cncf.helm.chart.content.v1.tar+gzip"},
			},
			args: args{
				digestFunc: func(store *memory.Store) string {
					chartDir := t.TempDir()
					chartName := "mychart"

					parent := filepath.Join(chartDir, "parent")
					require.NoError(t, os.Mkdir(parent, 0o755))

					chartPath := filepath.Join(parent, chartName)
					require.NoError(t, os.Mkdir(chartPath, 0o755))

					addFileToDirectory(t, chartPath, "Chart.yaml", "helm chart content")

					temp, err := os.CreateTemp(t.TempDir(), "")
					require.NoError(t, err)
					defer temp.Close()
					_, err = files.Tgz(parent, nil, nil, temp)
					require.NoError(t, err)
					_, err = temp.Seek(0, io.SeekStart)
					require.NoError(t, err)
					chartBlob, err := io.ReadAll(temp)
					require.NoError(t, err)

					// Create provenance layer
					provenanceBlob := []byte("provenance data")

					return generateManifestWithConfig(t, store, "application/vnd.cncf.helm.config.v1+json",
						layerConf{content.NewDescriptorFromBytes("application/vnd.cncf.helm.chart.content.v1.tar+gzip", chartBlob), chartBlob},
						layerConf{content.NewDescriptorFromBytes("application/vnd.cncf.helm.chart.provenance.v1.prov", provenanceBlob), provenanceBlob})
				},
				postValidationFunc: func(_, path string, _ Client, _ fields, _ args) {
					// Verify only chart content was extracted, not provenance
					chartDir, err := os.ReadDir(path)
					require.NoError(t, err)
					require.Len(t, chartDir, 1)
					require.Equal(t, "Chart.yaml", chartDir[0].Name())

					chartYaml, err := os.Open(filepath.Join(path, chartDir[0].Name()))
					require.NoError(t, err)
					contents, err := io.ReadAll(chartYaml)
					require.NoError(t, err)
					require.Equal(t, "helm chart content", string(contents))
				},
				manifestMaxExtractedSize:        10000,
				disableManifestMaxExtractedSize: false,
			},
		},
		{
			name: "helm chart with multiple layers (attestation + provenance + chart content) should succeed",
			fields: fields{
				allowedMediaTypes: []string{"application/vnd.cncf.helm.chart.content.v1.tar+gzip"},
			},
			args: args{
				digestFunc: func(store *memory.Store) string {
					chartDir := t.TempDir()
					chartName := "mychart"

					parent := filepath.Join(chartDir, "parent")
					require.NoError(t, os.Mkdir(parent, 0o755))

					chartPath := filepath.Join(parent, chartName)
					require.NoError(t, os.Mkdir(chartPath, 0o755))

					addFileToDirectory(t, chartPath, "Chart.yaml", "multi-layer chart")
					addFileToDirectory(t, chartPath, "values.yaml", "key: value")

					temp, err := os.CreateTemp(t.TempDir(), "")
					require.NoError(t, err)
					defer temp.Close()
					_, err = files.Tgz(parent, nil, nil, temp)
					require.NoError(t, err)
					_, err = temp.Seek(0, io.SeekStart)
					require.NoError(t, err)
					chartBlob, err := io.ReadAll(temp)
					require.NoError(t, err)

					// Create multiple non-content layers
					attestationBlob := []byte("attestation data")
					provenanceBlob := []byte("provenance data")

					return generateManifestWithConfig(t, store, "application/vnd.cncf.helm.config.v1+json",
						layerConf{content.NewDescriptorFromBytes("application/vnd.in-toto+json", attestationBlob), attestationBlob},
						layerConf{content.NewDescriptorFromBytes("application/vnd.cncf.helm.chart.content.v1.tar+gzip", chartBlob), chartBlob},
						layerConf{content.NewDescriptorFromBytes("application/vnd.cncf.helm.chart.provenance.v1.prov", provenanceBlob), provenanceBlob})
				},
				postValidationFunc: func(_, path string, _ Client, _ fields, _ args) {
					// Verify only chart content was extracted
					chartDir, err := os.ReadDir(path)
					require.NoError(t, err)
					require.Len(t, chartDir, 2) // Chart.yaml and values.yaml

					files := make(map[string]bool)
					for _, f := range chartDir {
						files[f.Name()] = true
					}
					require.True(t, files["Chart.yaml"])
					require.True(t, files["values.yaml"])

					// Ensure no provenance or attestation files were extracted
					require.False(t, files["provenance"])
					require.False(t, files["attestation"])
				},
				manifestMaxExtractedSize:        10000,
				disableManifestMaxExtractedSize: false,
			},
		},
		{
			name: "helm chart with only provenance layer should fail (no chart content)",
			fields: fields{
				allowedMediaTypes: []string{"application/vnd.cncf.helm.chart.content.v1.tar+gzip"},
			},
			args: args{
				digestFunc: func(store *memory.Store) string {
					provenanceBlob := []byte("provenance data")
					return generateManifestWithConfig(t, store, "application/vnd.cncf.helm.config.v1+json",
						layerConf{content.NewDescriptorFromBytes("application/vnd.cncf.helm.chart.provenance.v1.prov", provenanceBlob), provenanceBlob})
				},
				manifestMaxExtractedSize:        1000,
				disableManifestMaxExtractedSize: false,
			},
			expectedError: errors.New("expected only a single oci content layer, got 0"),
		},
		{
			name: "non-helm OCI with multiple content layers should still fail",
			fields: fields{
				allowedMediaTypes: []string{imagev1.MediaTypeImageLayerGzip},
			},
			args: args{
				digestFunc: func(store *memory.Store) string {
					layerBlob1 := createGzippedTarWithContent(t, "file1.yaml", "content1")
					layerBlob2 := createGzippedTarWithContent(t, "file2.yaml", "content2")
					// Using standard image config, not Helm config
					return generateManifest(t, store,
						layerConf{content.NewDescriptorFromBytes(imagev1.MediaTypeImageLayerGzip, layerBlob1), layerBlob1},
						layerConf{content.NewDescriptorFromBytes(imagev1.MediaTypeImageLayerGzip, layerBlob2), layerBlob2})
				},
				manifestMaxExtractedSize:        1000,
				disableManifestMaxExtractedSize: false,
			},
			expectedError: errors.New("expected only a single oci content layer, got 2"),
		},
		{
			name: "helm chart with extra content layer should succeed and ignore extra layer",
			fields: fields{
				allowedMediaTypes: []string{"application/vnd.cncf.helm.chart.content.v1.tar+gzip", imagev1.MediaTypeImageLayerGzip},
			},
			args: args{
				digestFunc: func(store *memory.Store) string {
					chartDir := t.TempDir()
					chartName := "mychart"

					parent := filepath.Join(chartDir, "parent")
					require.NoError(t, os.Mkdir(parent, 0o755))

					chartPath := filepath.Join(parent, chartName)
					require.NoError(t, os.Mkdir(chartPath, 0o755))

					addFileToDirectory(t, chartPath, "Chart.yaml", "chart with extra docker layer")

					temp, err := os.CreateTemp(t.TempDir(), "")
					require.NoError(t, err)
					defer temp.Close()
					_, err = files.Tgz(parent, nil, nil, temp)
					require.NoError(t, err)
					_, err = temp.Seek(0, io.SeekStart)
					require.NoError(t, err)
					chartBlob, err := io.ReadAll(temp)
					require.NoError(t, err)

					// Extra OCI layer that Docker/some registries add
					extraLayerBlob := createGzippedTarWithContent(t, "extra.txt", "extra layer content")

					// Helm chart with proper Helm content layer + extra OCI layer that should be ignored
					return generateManifestWithConfig(t, store, "application/vnd.cncf.helm.config.v1+json",
						layerConf{content.NewDescriptorFromBytes("application/vnd.cncf.helm.chart.content.v1.tar+gzip", chartBlob), chartBlob},
						layerConf{content.NewDescriptorFromBytes(imagev1.MediaTypeImageLayerGzip, extraLayerBlob), extraLayerBlob})
				},
				postValidationFunc: func(_, path string, _ Client, _ fields, _ args) {
					// Verify only Helm chart content was extracted, not the extra OCI layer
					chartDir, err := os.ReadDir(path)
					require.NoError(t, err)
					require.Len(t, chartDir, 1)
					require.Equal(t, "Chart.yaml", chartDir[0].Name())

					chartYaml, err := os.Open(filepath.Join(path, chartDir[0].Name()))
					require.NoError(t, err)
					contents, err := io.ReadAll(chartYaml)
					require.NoError(t, err)
					require.Equal(t, "chart with extra docker layer", string(contents))
				},
				manifestMaxExtractedSize:        10000,
				disableManifestMaxExtractedSize: false,
			},
		},
		{
			name: "helm chart with extra OCI layer + provenance should extract only helm chart content",
			fields: fields{
				allowedMediaTypes: []string{"application/vnd.cncf.helm.chart.content.v1.tar+gzip", imagev1.MediaTypeImageLayerGzip},
			},
			args: args{
				digestFunc: func(store *memory.Store) string {
					chartDir := t.TempDir()
					chartName := "mychart"

					parent := filepath.Join(chartDir, "parent")
					require.NoError(t, os.Mkdir(parent, 0o755))

					chartPath := filepath.Join(parent, chartName)
					require.NoError(t, os.Mkdir(chartPath, 0o755))

					templatesPath := filepath.Join(chartPath, "templates")
					require.NoError(t, os.Mkdir(templatesPath, 0o755))

					addFileToDirectory(t, chartPath, "Chart.yaml", "multi-layer helm chart")
					addFileToDirectory(t, templatesPath, "deployment.yaml", "apiVersion: apps/v1")

					temp, err := os.CreateTemp(t.TempDir(), "")
					require.NoError(t, err)
					defer temp.Close()
					_, err = files.Tgz(parent, nil, nil, temp)
					require.NoError(t, err)
					_, err = temp.Seek(0, io.SeekStart)
					require.NoError(t, err)
					chartBlob, err := io.ReadAll(temp)
					require.NoError(t, err)

					provenanceBlob := []byte("provenance data")
					extraLayerBlob := createGzippedTarWithContent(t, "extra.txt", "extra oci layer")

					// Helm chart with: Helm content layer + extra OCI layer + provenance
					// Only the Helm content layer should be extracted
					return generateManifestWithConfig(t, store, "application/vnd.cncf.helm.config.v1+json",
						layerConf{content.NewDescriptorFromBytes("application/vnd.cncf.helm.chart.content.v1.tar+gzip", chartBlob), chartBlob},
						layerConf{content.NewDescriptorFromBytes(imagev1.MediaTypeImageLayerGzip, extraLayerBlob), extraLayerBlob},
						layerConf{content.NewDescriptorFromBytes("application/vnd.cncf.helm.chart.provenance.v1.prov", provenanceBlob), provenanceBlob})
				},
				postValidationFunc: func(_, path string, _ Client, _ fields, _ args) {
					// Verify only Helm chart content was extracted
					entries, err := os.ReadDir(path)
					require.NoError(t, err)
					require.Len(t, entries, 2) // Chart.yaml and templates dir

					files := make(map[string]bool)
					for _, e := range entries {
						files[e.Name()] = true
					}
					require.True(t, files["Chart.yaml"])
					require.True(t, files["templates"])

					// Verify Chart.yaml content
					chartYaml, err := os.ReadFile(filepath.Join(path, "Chart.yaml"))
					require.NoError(t, err)
					require.YAMLEq(t, "multi-layer helm chart", string(chartYaml))

					// Verify templates/deployment.yaml exists
					deploymentYaml, err := os.ReadFile(filepath.Join(path, "templates", "deployment.yaml"))
					require.NoError(t, err)
					require.YAMLEq(t, "apiVersion: apps/v1", string(deploymentYaml))

					// Ensure extra OCI layer and provenance were not extracted
					require.False(t, files["extra.txt"])
					require.False(t, files["provenance"])
				},
				manifestMaxExtractedSize:        10000,
				disableManifestMaxExtractedSize: false,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := memory.New()
			sha := tt.args.digestFunc(store)

			c := newClientWithLock(tt.fields.repoURL, globalLock, store, tt.fields.tagsFunc, func(_ context.Context) error {
				return nil
			}, nil, tt.fields.allowedMediaTypes,
				WithImagePaths(cacheDir),
				WithManifestMaxExtractedSize(tt.args.manifestMaxExtractedSize),
				WithDisableManifestMaxExtractedSize(tt.args.disableManifestMaxExtractedSize),
				WithEventHandlers(fakeEventHandlers(t, tt.fields.repoURL)))
			path, gotCloser, err := c.Extract(t.Context(), sha)

			if tt.expectedError != nil {
				// The digest depends on the Go version's gzip output, so it is substituted rather than hardcoded.
				require.EqualError(t, err, strings.ReplaceAll(tt.expectedError.Error(), "{{digest}}", sha))
				if path != "" {
					require.NoDirExists(t, path, "partially extracted directory must be removed on failure")
				}
				return
			}

			require.NoError(t, err)
			require.NotEmpty(t, path)
			require.NotNil(t, gotCloser)

			exists, err := fileExists(path)
			require.True(t, exists)
			require.NoError(t, err)

			if tt.args.postValidationFunc != nil {
				tt.args.postValidationFunc(sha, path, c, tt.fields, tt.args)
			}

			require.NoError(t, gotCloser.Close())

			exists, err = fileExists(path)
			require.False(t, exists)
			require.NoError(t, err)
		})
	}
}

func Test_nativeOCIClient_ResolveRevision(t *testing.T) {
	store := memory.New()
	data := []byte("")
	descriptor := imagev1.Descriptor{
		MediaType: "",
		Digest:    digest.FromBytes(data),
	}
	require.NoError(t, store.Push(t.Context(), descriptor, bytes.NewReader(data)))
	require.NoError(t, store.Tag(t.Context(), descriptor, "latest"))
	require.NoError(t, store.Tag(t.Context(), descriptor, "1.2.0"))
	require.NoError(t, store.Tag(t.Context(), descriptor, "v1.2.0"))
	require.NoError(t, store.Tag(t.Context(), descriptor, descriptor.Digest.String()))

	type fields struct {
		repoURL           string
		repo              oras.ReadOnlyTarget
		tagsFunc          func(context.Context, string) (tags []string, err error)
		allowedMediaTypes []string
	}
	tests := []struct {
		name           string
		fields         fields
		revision       string
		noCache        bool
		expectedDigest string
		expectedError  error
	}{
		{
			name:     "resolve semantic version constraint",
			revision: "^1.0.0",
			fields: fields{repo: store, tagsFunc: func(context.Context, string) (tags []string, err error) {
				return []string{"1.0.0", "1.1.0", "1.2.0", "2.0.0"}, nil
			}},
			expectedDigest: descriptor.Digest.String(),
		},
		{
			name:     "resolve exact version",
			revision: "1.2.0",
			fields: fields{repo: store, tagsFunc: func(context.Context, string) (tags []string, err error) {
				return []string{"1.0.0", "1.1.0", "1.2.0", "2.0.0"}, nil
			}},
			expectedDigest: descriptor.Digest.String(),
		},
		{
			name:     "resolve digest directly",
			revision: descriptor.Digest.String(),
			fields: fields{repo: store, tagsFunc: func(context.Context, string) (tags []string, err error) {
				return []string{}, errors.New("this should not be invoked")
			}},
			expectedDigest: descriptor.Digest.String(),
		},
		{
			name:     "no matching version for constraint",
			revision: "^3.0.0",
			fields: fields{repo: store, tagsFunc: func(context.Context, string) (tags []string, err error) {
				return []string{"1.0.0", "1.1.0", "1.2.0", "2.0.0"}, nil
			}},
			expectedError: errors.New("no version for constraints: version matching constraint not found in 4 tags"),
		},
		{
			name:     "error fetching tags",
			revision: "^1.0.0",
			fields: fields{repo: store, tagsFunc: func(context.Context, string) (tags []string, err error) {
				return []string{}, errors.New("some random error")
			}},
			expectedError: errors.New("error fetching tags: failed to get tags: some random error"),
		},
		{
			name:     "error resolving digest",
			revision: "sha256:abc123",
			fields: fields{repo: store, tagsFunc: func(context.Context, string) (tags []string, err error) {
				return []string{"1.0.0", "1.1.0", "1.2.0", "2.0.0"}, nil
			}},
			expectedError: errors.New("cannot get digest for revision sha256:abc123: sha256:abc123: not found"),
		},
		{
			name:     "resolve latest tag",
			revision: "latest",
			fields: fields{repo: store, tagsFunc: func(context.Context, string) (tags []string, err error) {
				return []string{"1.0.0", "1.1.0", "1.2.0", "2.0.0", "latest"}, nil
			}},
			expectedDigest: descriptor.Digest.String(),
		},
		{
			name:     "resolve with complex semver constraint",
			revision: ">=1.0.0 <2.0.0",
			fields: fields{repo: store, tagsFunc: func(context.Context, string) (tags []string, err error) {
				return []string{"0.9.0", "1.0.0", "1.1.0", "1.2.0", "2.0.0", "2.1.0"}, nil
			}},
			expectedDigest: descriptor.Digest.String(),
		},
		{
			name:     "resolve with only non-semver tags",
			revision: "^1.0.0",
			fields: fields{repo: store, tagsFunc: func(context.Context, string) (tags []string, err error) {
				return []string{"latest", "stable", "prod", "dev"}, nil
			}},
			expectedError: errors.New("no version for constraints: version matching constraint not found in 4 tags"),
		},
		{
			name:     "resolve explicit tag",
			revision: "v1.2.0",
			fields: fields{repo: store, tagsFunc: func(context.Context, string) (tags []string, err error) {
				return []string{}, errors.New("this should not be invoked")
			}},
			expectedError:  nil,
			expectedDigest: descriptor.Digest.String(),
		},
		{
			name:     "resolve with empty tag list",
			revision: "^1.0.0",
			fields: fields{repo: store, tagsFunc: func(context.Context, string) (tags []string, err error) {
				return []string{}, nil
			}},
			expectedError: errors.New("no version for constraints: version matching constraint not found in 0 tags"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newClientWithLock(tt.fields.repoURL, globalLock, tt.fields.repo, tt.fields.tagsFunc, func(_ context.Context) error {
				return nil
			}, nil, tt.fields.allowedMediaTypes, WithEventHandlers(fakeEventHandlers(t, tt.fields.repoURL)))
			got, err := c.ResolveRevision(t.Context(), tt.revision, tt.noCache)
			if tt.expectedError != nil {
				require.EqualError(t, err, tt.expectedError.Error())
				return
			}

			require.NoError(t, err)
			if got != tt.expectedDigest {
				t.Errorf("ResolveRevision() got = %v, expectedDigest %v", got, tt.expectedDigest)
			}
		})
	}
}

type fakeTagsCache struct {
	data []byte
}

func (f *fakeTagsCache) SetOCITags(_ string, indexData []byte) error {
	f.data = indexData
	return nil
}

func (f *fakeTagsCache) GetOCITags(_ string, indexData *[]byte) error {
	*indexData = f.data
	return nil
}

// Regression test for https://github.com/argoproj/argo-cd/issues/30117:
// GetTags must store the fetched tags, not the empty cache-read buffer.
func Test_nativeOCIClient_GetTagsUsesCache(t *testing.T) {
	calls := 0
	tagsFunc := func(context.Context, string) ([]string, error) {
		calls++
		return []string{"1.0.0", "1.1.0_build.1"}, nil
	}
	repoURL := "example.com/myorg/myrepo"
	c := newClientWithLock(repoURL, globalLock, memory.New(), tagsFunc, func(context.Context) error {
		return nil
	}, nil, nil, WithIndexCache(&fakeTagsCache{}), WithEventHandlers(fakeEventHandlers(t, repoURL)))

	for range 2 {
		tags, err := c.GetTags(t.Context(), false)
		require.NoError(t, err)
		assert.Equal(t, []string{"1.0.0", "1.1.0+build.1"}, tags)
	}
	assert.Equal(t, 1, calls, "the second call should be served from the cache")
}

func Test_nativeOCIClient_DigestMetadata(t *testing.T) {
	// Regression test for https://github.com/argoproj/argo-cd/issues/27521:
	// DigestMetadata must work on any replica without relying on a local tar
	// populated by a prior Extract.
	pushManifest := func(t *testing.T, store *memory.Store, annotations map[string]string) string {
		t.Helper()
		configBlob := []byte("config")
		configDesc := content.NewDescriptorFromBytes("application/vnd.cncf.helm.config.v1+json", configBlob)
		manifestBlob, err := json.Marshal(imagev1.Manifest{
			SchemaVersion: 2,
			Config:        configDesc,
			Annotations:   annotations,
		})
		require.NoError(t, err)
		manifestDesc := content.NewDescriptorFromBytes(imagev1.MediaTypeImageManifest, manifestBlob)
		require.NoError(t, store.Push(t.Context(), configDesc, bytes.NewReader(configBlob)))
		require.NoError(t, store.Push(t.Context(), manifestDesc, bytes.NewReader(manifestBlob)))
		require.NoError(t, store.Tag(t.Context(), manifestDesc, manifestDesc.Digest.String()))
		return manifestDesc.Digest.String()
	}

	t.Run("succeeds without any local tar cache", func(t *testing.T) {
		store := memory.New()
		annotations := map[string]string{
			"org.opencontainers.image.version": "1.2.3",
			"org.opencontainers.image.authors": "me@example.com",
		}
		sha := pushManifest(t, store, annotations)

		// Note: no WithImagePaths — there is no local cache directory at all,
		// mirroring a repo-server replica that never ran Extract for this digest.
		c := newClientWithLock("repo", globalLock, store, nil, func(_ context.Context) error { return nil }, nil, nil,
			WithEventHandlers(fakeEventHandlers(t, "repo")))

		manifest, err := c.DigestMetadata(t.Context(), sha)
		require.NoError(t, err)
		require.NotNil(t, manifest)
		assert.Equal(t, annotations, manifest.Annotations)
	})

	t.Run("propagates not-found errors from the remote", func(t *testing.T) {
		store := memory.New()
		c := newClientWithLock("repo", globalLock, store, nil, func(_ context.Context) error { return nil }, nil, nil,
			WithEventHandlers(fakeEventHandlers(t, "repo")))

		_, err := c.DigestMetadata(t.Context(), "sha256:0000000000000000000000000000000000000000000000000000000000000000")
		require.Error(t, err)
	})
}

func TestNewClientUsesHTTP2(t *testing.T) {
	t.Parallel()
	t.Run("should negotiate HTTP/2 when TLS is configured", func(t *testing.T) {
		t.Parallel()
		var requestProtos []string
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requestProtos = append(requestProtos, r.Proto)
			t.Logf("called %s with proto %s", r.URL.Path, r.Proto)
			w.WriteHeader(http.StatusOK)
		}))
		// httptest.NewTLSServer only advertises http/1.1 in ALPN, so we must
		// configure the server to also offer h2 for HTTP/2 negotiation to work.
		server.TLS = &tls.Config{NextProtos: []string{"h2", "http/1.1"}}
		server.StartTLS()
		t.Cleanup(server.Close)

		serverURL, err := url.Parse(server.URL)
		require.NoError(t, err)

		// NewClient expects oci://host/path format.
		repoURL := "oci://" + serverURL.Host + "/myorg/myrepo"
		client, err := NewClient(repoURL, Creds{InsecureSkipVerify: true}, "", "", nil,
			WithEventHandlers(fakeEventHandlers(t, serverURL.Host+"/myorg/myrepo")))
		require.NoError(t, err)

		// TestRepo pings the registry's /v2/ endpoint, exercising the transport.
		_, _ = client.TestRepo(t.Context())

		require.NotEmpty(t, requestProtos, "expected at least one request to the server")
		hasHTTP2 := slices.Contains(requestProtos, "HTTP/2.0")
		assert.True(t, hasHTTP2, "expected at least one HTTP/2 request, but got protocols: %v", requestProtos)
	})
}

func Test_nativeOCIClient_TestRepo(t *testing.T) {
	t.Parallel()
	unauthorized := &errcode.ErrorResponse{StatusCode: http.StatusUnauthorized}
	forbidden := &errcode.ErrorResponse{StatusCode: http.StatusForbidden}
	serverError := &errcode.ErrorResponse{StatusCode: http.StatusInternalServerError}
	repoPingErr := errors.New("repository-scoped request failed")

	tests := []struct {
		name         string
		pingErr      error
		repoPingErr  error
		noTagPage    bool
		wantRepoPing bool
		wantErrs     []error
	}{
		{name: "registry ping succeeds"},
		{name: "network error does not fall back", pingErr: io.ErrUnexpectedEOF, wantErrs: []error{io.ErrUnexpectedEOF}},
		{name: "server error does not fall back", pingErr: serverError, wantErrs: []error{serverError}},
		{name: "401 falls back", pingErr: fmt.Errorf("wrapped: %w", unauthorized), wantRepoPing: true},
		{name: "403 falls back", pingErr: forbidden, wantRepoPing: true},
		{name: "400 falls back", pingErr: &errcode.ErrorResponse{StatusCode: http.StatusBadRequest}, wantRepoPing: true},
		{name: "404 on the registry root falls back", pingErr: errdef.ErrNotFound, wantRepoPing: true},
		{name: "fallback without a tag page succeeds", pingErr: unauthorized, noTagPage: true, wantRepoPing: true},
		{name: "failed fallback reports both errors", pingErr: unauthorized, repoPingErr: repoPingErr, wantRepoPing: true, wantErrs: []error{unauthorized, repoPingErr}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			repoPinged := false
			c := newClientWithLock("repo", globalLock, memory.New(), nil,
				func(context.Context) error { return tt.pingErr },
				func(_ context.Context, _ string, fn func([]string) error) error {
					repoPinged = true
					if tt.repoPingErr != nil || tt.noTagPage {
						return tt.repoPingErr
					}
					return fn([]string{"1.0.0"})
				},
				nil, WithEventHandlers(fakeEventHandlers(t, "repo")))

			ok, err := c.TestRepo(t.Context())
			assert.Equal(t, tt.wantRepoPing, repoPinged)
			assert.Equal(t, len(tt.wantErrs) == 0, ok)
			if len(tt.wantErrs) == 0 {
				require.NoError(t, err)
			}
			for _, want := range tt.wantErrs {
				require.ErrorIs(t, err, want)
			}
		})
	}
}

// Test_NewClient_TestRepoScopedFallback runs TestRepo against a registry that, like quay.io,
// only issues anonymous tokens that name a repository.
func Test_NewClient_TestRepoScopedFallback(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var requests []string
	var realm string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.URL.String())
		mu.Unlock()
		challenge := fmt.Sprintf(`Bearer realm=%q,service="registry"`, realm)
		switch {
		case r.URL.Path == "/token":
			if r.URL.Query().Get("scope") == "" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"token":"anon"}`))
		case r.Header.Get("Authorization") != "Bearer anon":
			if r.URL.Path != "/v2/" {
				challenge += `,scope="repository:myorg/myrepo:pull"`
			}
			w.Header().Set("WWW-Authenticate", challenge)
			w.WriteHeader(http.StatusUnauthorized)
		case r.URL.Path == "/v2/myorg/myrepo/tags/list":
			if r.URL.Query().Get("last") == "" {
				w.Header().Set("Link", `</v2/myorg/myrepo/tags/list?last=1.0.0>; rel="next"`)
			}
			_, _ = w.Write([]byte(`{"name":"myorg/myrepo","tags":["1.0.0"]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	realm = server.URL + "/token"
	host := strings.TrimPrefix(server.URL, "http://")

	client, err := NewClient("oci://"+host+"/myorg/myrepo", Creds{InsecureHTTPOnly: true}, "", "", nil,
		WithEventHandlers(fakeEventHandlers(t, host+"/myorg/myrepo")))
	require.NoError(t, err)
	ok, err := client.TestRepo(t.Context())
	require.NoError(t, err)
	assert.True(t, ok)

	mu.Lock()
	defer mu.Unlock()
	assert.Contains(t, requests, "/v2/")
	assert.Contains(t, requests, "/v2/myorg/myrepo/tags/list?n=1")
	for _, r := range requests {
		assert.NotContains(t, r, "last=", "expected only the first page of tags to be listed")
	}
}

func fakeEventHandlers(t *testing.T, repoURL string) EventHandlers {
	t.Helper()
	return EventHandlers{
		OnExtract:         func(repo string) func() { return func() { require.Equal(t, repoURL, repo) } },
		OnResolveRevision: func(repo string) func() { return func() { require.Equal(t, repoURL, repo) } },
		OnDigestMetadata:  func(repo string) func() { return func() { require.Equal(t, repoURL, repo) } },
		OnTestRepo:        func(repo string) func() { return func() { require.Equal(t, repoURL, repo) } },
		OnGetTags:         func(repo string) func() { return func() { require.Equal(t, repoURL, repo) } },
		OnGetTagsFail: func(repo string) func() {
			return func() { require.Equal(t, repoURL, repo) }
		},
		OnTestRepoFail: func(repo string) func() {
			return func() { require.Equal(t, repoURL, repo) }
		},
		OnExtractFail: func(repo string) func(revision string) {
			return func(_ string) { require.Equal(t, repoURL, repo) }
		},
		OnResolveRevisionFail: func(repo string) func(revision string) {
			return func(_ string) { require.Equal(t, repoURL, repo) }
		},
		OnDigestMetadataFail: func(repo string) func(revision string) {
			return func(_ string) { require.Equal(t, repoURL, repo) }
		},
	}
}

func Test_getOCIManifest(t *testing.T) {
	pushManifest := func(t *testing.T, store *memory.Store, m imagev1.Manifest) string {
		t.Helper()
		blob, err := json.Marshal(m)
		require.NoError(t, err)
		desc := content.NewDescriptorFromBytes(imagev1.MediaTypeImageManifest, blob)
		require.NoError(t, store.Push(t.Context(), desc, bytes.NewReader(blob)))
		require.NoError(t, store.Tag(t.Context(), desc, desc.Digest.String()))
		return desc.Digest.String()
	}

	t.Run("decodes a normal manifest", func(t *testing.T) {
		store := memory.New()
		digest := pushManifest(t, store, imagev1.Manifest{
			SchemaVersion: 2,
			Config:        content.NewDescriptorFromBytes(imagev1.MediaTypeImageConfig, []byte("config")),
		})

		manifest, err := getOCIManifest(t.Context(), digest, store)
		require.NoError(t, err)
		assert.Equal(t, 2, manifest.SchemaVersion)
	})

	t.Run("rejects an oversized manifest", func(t *testing.T) {
		// A malicious or misbehaving registry could return an arbitrarily large
		// manifest to force the repo-server to buffer it entirely into memory.
		// The io.LimitReader guard truncates the stream, so decoding must fail
		// rather than reading the whole blob.
		store := memory.New()
		digest := pushManifest(t, store, imagev1.Manifest{
			SchemaVersion: 2,
			Config:        content.NewDescriptorFromBytes(imagev1.MediaTypeImageConfig, []byte("config")),
			Annotations:   map[string]string{"pad": strings.Repeat("a", maxOCIManifestSize)},
		})

		_, err := getOCIManifest(t.Context(), digest, store)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "error decoding oci manifest")
	})
}

type mapTagsCache struct {
	mu      sync.Mutex
	entries map[string][]byte
}

func newMapTagsCache() *mapTagsCache {
	return &mapTagsCache{entries: make(map[string][]byte)}
}

func (m *mapTagsCache) SetOCITags(repo string, indexData []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.entries[repo] = append([]byte(nil), indexData...)
	return nil
}

func (m *mapTagsCache) GetOCITags(repo string, indexData *[]byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.entries[repo]
	if !ok {
		return utilcache.ErrCacheMiss
	}
	*indexData = append([]byte(nil), v...)
	return nil
}

func TestOCIAuthCacheScopeAndTagsKey(t *testing.T) {
	t.Parallel()
	const repoURL = "oci://registry.example.com/private/app"

	credsA1 := Creds{Username: "proj-a", Password: "oci-secret-password-a", CertData: []byte("cert-a"), KeyData: []byte("key-a")}
	credsA2 := Creds{Username: "proj-a", Password: "oci-secret-password-a", CertData: []byte("cert-a"), KeyData: []byte("key-a")}
	credsB := Creds{Username: "proj-b", Password: "oci-secret-password-b"}
	credsAnon := Creds{}

	keyA1 := TagsCacheKey(repoURL, credsA1, "", "")
	keyA2 := TagsCacheKey("registry.example.com/private/app", credsA2, "", "")
	keyB := TagsCacheKey(repoURL, credsB, "", "")
	keyAnon := TagsCacheKey(repoURL, credsAnon, "", "")
	keyInsecure := TagsCacheKey(repoURL, credsA1, "http://puser:ppass@proxy:8080", "")

	assert.Equal(t, keyA1, keyA2, "identical credentials must share the same OCI tags cache key")
	assert.NotEqual(t, keyA1, keyB)
	assert.NotEqual(t, keyA1, keyAnon)
	assert.NotEqual(t, keyA1, keyInsecure)

	malformedKey := TagsCacheKey("oci://user:p%ss@registry.example.com/private/app", credsA1, "http://puser:ppass@proxy:8080", "")
	for _, secret := range []string{"oci-secret-password-a", "key-a", "p%ss", "ppass", "user:"} {
		assert.NotContains(t, keyA1, secret)
		assert.NotContains(t, malformedKey, secret)
	}
	assert.Contains(t, malformedKey, "redacted-url")
}

func Test_NewClient_GetTags_CrossProjectAuthIsolation(t *testing.T) {
	t.Parallel()
	const (
		validUser = "project-a"
		validPass = "oci-super-secret-pass"
	)

	var (
		mu          sync.Mutex
		tagRequests int
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != validUser || pass != validPass {
			w.Header().Set("WWW-Authenticate", `Basic realm="private-oci"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/v2/myorg/myrepo/tags/list" {
			mu.Lock()
			tagRequests++
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"name":"myorg/myrepo","tags":["1.0.0","2.0.0"]}`))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)

	host := strings.TrimPrefix(server.URL, "http://")
	repoURL := "oci://" + host + "/myorg/myrepo"
	sharedTagsCache := newMapTagsCache()

	clientA, err := NewClient(repoURL, Creds{Username: validUser, Password: validPass, InsecureHTTPOnly: true}, "", "", nil,
		WithIndexCache(sharedTagsCache), WithEventHandlers(fakeEventHandlers(t, host+"/myorg/myrepo")))
	require.NoError(t, err)
	clientASame, err := NewClient(repoURL, Creds{Username: validUser, Password: validPass, InsecureHTTPOnly: true}, "", "", nil,
		WithIndexCache(sharedTagsCache), WithEventHandlers(fakeEventHandlers(t, host+"/myorg/myrepo")))
	require.NoError(t, err)
	clientAnon, err := NewClient(repoURL, Creds{InsecureHTTPOnly: true}, "", "", nil,
		WithIndexCache(sharedTagsCache), WithEventHandlers(fakeEventHandlers(t, host+"/myorg/myrepo")))
	require.NoError(t, err)
	clientWrong, err := NewClient(repoURL, Creds{Username: "project-b", Password: "wrong", InsecureHTTPOnly: true}, "", "", nil,
		WithIndexCache(sharedTagsCache), WithEventHandlers(fakeEventHandlers(t, host+"/myorg/myrepo")))
	require.NoError(t, err)

	// 1. Project A populates oci-tags cache.
	tagsA, err := clientA.GetTags(t.Context(), false)
	require.NoError(t, err)
	assert.Equal(t, []string{"1.0.0", "2.0.0"}, tagsA)

	// 2. Unauthorized projects MUST miss oci-tags cache and fail auth.
	_, err = clientAnon.GetTags(t.Context(), false)
	require.Error(t, err, "unauthenticated project must not read cached OCI tags")
	_, err = clientWrong.GetTags(t.Context(), false)
	require.Error(t, err, "project with wrong creds must not read cached OCI tags")

	// 3. Another client with identical credentials hits oci-tags cache.
	tagsSame, err := clientASame.GetTags(t.Context(), false)
	require.NoError(t, err)
	assert.Equal(t, []string{"1.0.0", "2.0.0"}, tagsSame)

	mu.Lock()
	assert.Equal(t, 1, tagRequests, "identical credentials should reuse cached OCI tags without extra registry calls")
	mu.Unlock()
}
