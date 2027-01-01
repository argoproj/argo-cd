package path

import (
	"os"
	"path"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	fileutil "github.com/argoproj/argo-cd/v3/test/fixture/path"
)

func TestPathRoot(t *testing.T) {
	t.Parallel()
	_, err := Path("./testdata", "/")
	require.EqualError(t, err, "/: app path is absolute")
}

func TestPathAbsolute(t *testing.T) {
	t.Parallel()
	_, err := Path("./testdata", "/etc/passwd")
	require.EqualError(t, err, "/etc/passwd: app path is absolute")
}

func TestPathDotDot(t *testing.T) {
	t.Parallel()
	_, err := Path("./testdata", "..")
	require.EqualError(t, err, "..: app path outside root")
}

func TestPathDotDotSlash(t *testing.T) {
	t.Parallel()
	_, err := Path("./testdata", "../")
	require.EqualError(t, err, "../: app path outside root")
}

func TestPathSiblingWithSharedPrefix(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	root := path.Join(parent, "repo")
	require.NoError(t, os.MkdirAll(root, 0o755))
	require.NoError(t, os.MkdirAll(path.Join(parent, "repo-other", "app"), 0o755))

	_, err := Path(root, "../repo-other/app")
	require.EqualError(t, err, "../repo-other/app: app path outside root")
}

func TestPathDot(t *testing.T) {
	t.Parallel()
	_, err := Path("./testdata", ".")
	require.NoError(t, err)
}

func TestPathDotSlash(t *testing.T) {
	t.Parallel()
	_, err := Path("./testdata", "./")
	require.NoError(t, err)
}

func TestNonExistentPath(t *testing.T) {
	t.Parallel()
	_, err := Path("./testdata", "does-not-exist")
	require.EqualError(t, err, "does-not-exist: app path does not exist")
	require.ErrorIs(t, err, ErrAppPathDoesNotExist)
}

func TestPathNotDir(t *testing.T) {
	t.Parallel()
	_, err := Path("./testdata", "file.txt")
	require.EqualError(t, err, "file.txt: app path is not a directory")
}

func TestGoodSymlinks(t *testing.T) {
	t.Parallel()
	err := CheckOutOfBoundsSymlinks("./testdata/goodlink")
	require.NoError(t, err)
}

// Simple check of leaving the repo
func TestBadSymlinks(t *testing.T) {
	t.Parallel()
	err := CheckOutOfBoundsSymlinks("./testdata/badlink")
	var oobError *OutOfBoundsSymlinkError
	require.ErrorAs(t, err, &oobError)
	assert.Equal(t, "badlink", oobError.File)
}

// Crazy formatting check
func TestBadSymlinks2(t *testing.T) {
	t.Parallel()
	err := CheckOutOfBoundsSymlinks("./testdata/badlink2")
	var oobError *OutOfBoundsSymlinkError
	require.ErrorAs(t, err, &oobError)
	assert.Equal(t, "badlink", oobError.File)
}

// Make sure no part of the symlink can leave the repo, even if it ultimately targets inside the repo
func TestBadSymlinks3(t *testing.T) {
	t.Parallel()
	err := CheckOutOfBoundsSymlinks("./testdata/badlink3")
	var oobError *OutOfBoundsSymlinkError
	require.ErrorAs(t, err, &oobError)
	assert.Equal(t, "badlink", oobError.File)
}

func TestBadSymlinksExcluded(t *testing.T) {
	t.Parallel()
	err := CheckOutOfBoundsSymlinks("./testdata/badlink", "badlink")
	assert.NoError(t, err)
}

// No absolute symlinks allowed
func TestAbsSymlink(t *testing.T) {
	const testDir = "./testdata/abslink"
	wd, err := os.Getwd()
	require.NoError(t, err)
	t.Cleanup(func() {
		os.Remove(path.Join(testDir, "abslink"))
	})
	t.Chdir(testDir)
	require.NoError(t, fileutil.CreateSymlink(t, "/somethingbad", "abslink"))
	t.Chdir(wd)
	err = CheckOutOfBoundsSymlinks(testDir)
	var oobError *OutOfBoundsSymlinkError
	require.ErrorAs(t, err, &oobError)
	assert.Equal(t, "abslink", oobError.File)
}

func TestCheckOutOfBoundsSymlinks_SkippedFileDoesNotSkipSiblings(t *testing.T) {
	t.Parallel()

	t.Run("root .git file with sibling out-of-bounds symlink", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(root, ".git"), []byte("gitdir: /elsewhere/.git\n"), 0o644))
		require.NoError(t, fileutil.CreateSymlink(t, filepath.Join("..", "outside"), filepath.Join(root, "evil")))

		err := CheckOutOfBoundsSymlinks(root, ".git")
		var oobError *OutOfBoundsSymlinkError
		require.ErrorAs(t, err, &oobError)
		assert.Equal(t, "evil", oobError.File)
	})

	t.Run("root .git file with nested app out-of-bounds symlink", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(root, ".git"), []byte("gitdir: /elsewhere/.git\n"), 0o644))
		appDir := filepath.Join(root, "apps", "my-app")
		require.NoError(t, os.MkdirAll(appDir, 0o755))
		require.NoError(t, fileutil.CreateSymlink(t, filepath.Join("..", "..", "..", "outside"), filepath.Join(appDir, "evil")))

		err := CheckOutOfBoundsSymlinks(root, ".git")
		var oobError *OutOfBoundsSymlinkError
		require.ErrorAs(t, err, &oobError)
		assert.Equal(t, filepath.Join("apps", "my-app", "evil"), oobError.File)
	})

	t.Run("nested .git file with sibling out-of-bounds symlink", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		appDir := filepath.Join(root, "apps", "sub")
		require.NoError(t, os.MkdirAll(appDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(appDir, ".git"), []byte("gitdir: ../../.git/modules/apps/sub\n"), 0o644))
		require.NoError(t, fileutil.CreateSymlink(t, filepath.Join("..", "..", "..", "outside"), filepath.Join(appDir, "evil")))

		err := CheckOutOfBoundsSymlinks(root, filepath.Join("apps", "sub", ".git"))
		var oobError *OutOfBoundsSymlinkError
		require.ErrorAs(t, err, &oobError)
		assert.Equal(t, filepath.Join("apps", "sub", "evil"), oobError.File)
	})

	t.Run("skipped symlink to directory does not skip sibling out-of-bounds symlink", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		require.NoError(t, fileutil.CreateSymlink(t, "..", filepath.Join(root, "a_skipped")))
		require.NoError(t, fileutil.CreateSymlink(t, filepath.Join("..", "outside"), filepath.Join(root, "z_evil")))

		err := CheckOutOfBoundsSymlinks(root, "a_skipped")
		var oobError *OutOfBoundsSymlinkError
		require.ErrorAs(t, err, &oobError)
		assert.Equal(t, "z_evil", oobError.File)
	})
}

func TestCheckOutOfBoundsSymlinks_SkippedDirStillSkipped(t *testing.T) {
	t.Parallel()

	t.Run("symlink inside skipped directory is ignored", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		gitDir := filepath.Join(root, ".git")
		require.NoError(t, os.MkdirAll(gitDir, 0o755))
		require.NoError(t, fileutil.CreateSymlink(t, filepath.Join("..", "..", "outside"), filepath.Join(gitDir, "evil")))
		require.NoError(t, os.WriteFile(filepath.Join(root, "manifest.yaml"), []byte("kind: ConfigMap\n"), 0o644))

		err := CheckOutOfBoundsSymlinks(root, ".git")
		require.NoError(t, err)
	})

	t.Run("sibling symlink outside skipped directory is still caught", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		gitDir := filepath.Join(root, ".git")
		require.NoError(t, os.MkdirAll(gitDir, 0o755))
		require.NoError(t, fileutil.CreateSymlink(t, filepath.Join("..", "..", "outside"), filepath.Join(gitDir, "evil")))
		require.NoError(t, fileutil.CreateSymlink(t, filepath.Join("..", "outside"), filepath.Join(root, "z_evil")))

		err := CheckOutOfBoundsSymlinks(root, ".git")
		var oobError *OutOfBoundsSymlinkError
		require.ErrorAs(t, err, &oobError)
		assert.Equal(t, "z_evil", oobError.File)
	})
}

func TestCheckOutOfBoundsSymlinks_UnreadableEntryAfterSkippedFile(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("chmod 0000 does not prevent reading directories on Windows or as root")
	}

	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, ".git"), []byte("gitdir: /elsewhere/.git\n"), 0o644))
	unreadableDir := filepath.Join(root, "unreadable")
	require.NoError(t, os.Mkdir(unreadableDir, 0o755))
	require.NoError(t, os.Chmod(unreadableDir, 0o000))
	t.Cleanup(func() {
		_ = os.Chmod(unreadableDir, 0o755)
	})

	err := CheckOutOfBoundsSymlinks(root, ".git")
	require.ErrorIs(t, err, os.ErrPermission)
}

func getApp(annotation *string, sourcePath *string) *v1alpha1.Application {
	app := &v1alpha1.Application{
		Name: "test-app",
	}
	if annotation != nil {
		app.Annotations = make(map[string]string)
		app.Annotations[v1alpha1.AnnotationKeyManifestGeneratePaths] = *annotation
	}

	if sourcePath != nil {
		app.Spec.Source = &v1alpha1.ApplicationSource{
			Path: *sourcePath,
		}
	}

	return app
}

func getSourceHydratorApp(annotation *string, drySourcePath string, syncSourcePath string) *v1alpha1.Application {
	app := getApp(annotation, nil)
	app.Spec.SourceHydrator = &v1alpha1.SourceHydrator{
		DrySource: v1alpha1.DrySource{
			Path: drySourcePath,
		},
		SyncSource: v1alpha1.SyncSource{
			Path: syncSourcePath,
		},
	}

	return app
}

func Test_GetAppRefreshPaths(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		app           *v1alpha1.Application
		source        v1alpha1.ApplicationSource
		expectedPaths []string
	}{
		{
			name:          "single source without annotation",
			app:           getApp(nil, new("source/path")),
			source:        v1alpha1.ApplicationSource{Path: "source/path"},
			expectedPaths: []string{},
		},
		{
			name:          "single source with annotation",
			app:           getApp(new(".;dev/deploy;other/path"), new("source/path")),
			source:        v1alpha1.ApplicationSource{Path: "source/path"},
			expectedPaths: []string{"source/path", "source/path/dev/deploy", "source/path/other/path"},
		},
		{
			name:          "single source with empty annotation",
			app:           getApp(new(".;;"), new("source/path")),
			source:        v1alpha1.ApplicationSource{Path: "source/path"},
			expectedPaths: []string{"source/path"},
		},
		{
			name:          "single source with absolute path annotation",
			app:           getApp(new("/fullpath/deploy;other/path"), new("source/path")),
			source:        v1alpha1.ApplicationSource{Path: "source/path"},
			expectedPaths: []string{"fullpath/deploy", "source/path/other/path"},
		},
		{
			name:          "source hydrator sync source without annotation",
			app:           getSourceHydratorApp(nil, "dry/path", "sync/path"),
			source:        v1alpha1.ApplicationSource{Path: "sync/path"},
			expectedPaths: []string{"sync/path"},
		},
		{
			name:          "source hydrator dry source without annotation",
			app:           getSourceHydratorApp(nil, "dry/path", "sync/path"),
			source:        v1alpha1.ApplicationSource{Path: "dry/path"},
			expectedPaths: []string{},
		},
		{
			name:          "source hydrator sync source with annotation",
			app:           getSourceHydratorApp(new("deploy"), "dry/path", "sync/path"),
			source:        v1alpha1.ApplicationSource{Path: "sync/path"},
			expectedPaths: []string{"sync/path"},
		},
		{
			name:          "source hydrator dry source with annotation",
			app:           getSourceHydratorApp(new("deploy"), "dry/path", "sync/path"),
			source:        v1alpha1.ApplicationSource{Path: "dry/path"},
			expectedPaths: []string{"dry/path/deploy"},
		},
		{
			name:   "annotation paths with spaces after semicolon",
			app:    getApp(new(".; dev/deploy; other/path"), new("source/path")),
			source: v1alpha1.ApplicationSource{Path: "source/path"},
			expectedPaths: []string{
				"source/path",
				"source/path/dev/deploy",
				"source/path/other/path",
			},
		},
		{
			name:   "annotation paths with spaces before semicolon",
			app:    getApp(new(". ;dev/deploy ;other/path"), new("source/path")),
			source: v1alpha1.ApplicationSource{Path: "source/path"},
			expectedPaths: []string{
				"source/path",
				"source/path/dev/deploy",
				"source/path/other/path",
			},
		},
		{
			name:   "annotation paths with spaces around absolute path",
			app:    getApp(new(" /fullpath/deploy ; other/path "), new("source/path")),
			source: v1alpha1.ApplicationSource{Path: "source/path"},
			expectedPaths: []string{
				"fullpath/deploy",
				"source/path/other/path",
			},
		},
		{
			name:   "annotation paths only spaces and separators",
			app:    getApp(new(" ; ; . ; "), new("source/path")),
			source: v1alpha1.ApplicationSource{Path: "source/path"},
			expectedPaths: []string{
				"source/path",
			},
		},
	}

	for _, tt := range tests {
		ttc := tt
		t.Run(ttc.name, func(t *testing.T) {
			t.Parallel()
			assert.ElementsMatch(t, ttc.expectedPaths, GetSourceRefreshPaths(ttc.app, ttc.source), "GetAppRefreshPath()")
		})
	}
}

func TestAppFilesHaveChanged_MonoRepoSiblingPaths(t *testing.T) {
	t.Parallel()

	app1Paths := GetSourceRefreshPaths(
		getApp(new("."), new("app/testargo1")),
		v1alpha1.ApplicationSource{Path: "app/testargo1"},
	)
	app2Paths := GetSourceRefreshPaths(
		getApp(new("."), new("app/testargo2")),
		v1alpha1.ApplicationSource{Path: "app/testargo2"},
	)

	changedFiles := []string{"app/testargo2/values.yaml"}

	assert.False(t, AppFilesHaveChanged(app1Paths, changedFiles), "sibling app path change must not affect testargo1")
	assert.True(t, AppFilesHaveChanged(app2Paths, changedFiles), "testargo2 must refresh when its own path changes")
}

func TestAppFilesHaveChanged_EmptyChangedFilesAssumesRefresh(t *testing.T) {
	t.Parallel()

	paths := []string{"app/testargo1"}
	assert.True(t, AppFilesHaveChanged(paths, nil))
}
