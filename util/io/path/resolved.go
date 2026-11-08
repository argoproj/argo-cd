package path

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	log "github.com/sirupsen/logrus"

	utilio "github.com/argoproj/argo-cd/v3/util/io"
)

// ResolvedFilePath represents a resolved file path and is intended to prevent unintentional use of an unverified file
// path. It is always either a URL or an absolute path.
type ResolvedFilePath string

// ResolvedFileOrDirectoryPath represents a resolved file or directory path and is intended to prevent unintentional use
// of an unverified file or directory path. It is an absolute path.
type ResolvedFileOrDirectoryPath string

// isURLSchemeAllowed returns true if the protocol scheme is in the list of
// allowed URL schemes.
func isURLSchemeAllowed(scheme string, allowed []string) bool {
	isAllowed := false
	if len(allowed) > 0 {
		for _, s := range allowed {
			if strings.EqualFold(scheme, s) {
				isAllowed = true
				break
			}
		}
	}

	// Empty scheme means local file
	return isAllowed && scheme != ""
}

// We do not provide the path in the error message, because it will be
// returned to the user and could be used for information gathering.
// Instead, we log the concrete error details.
func resolveFailure(path string, err error) error {
	log.Errorf("failed to resolve path '%s': %v", path, err)
	return errors.New("internal error: failed to resolve path. Check logs for more details")
}

func ResolveFileOrDirectoryPath(appPath, repoRoot, dir string) (ResolvedFileOrDirectoryPath, error) {
	path, err := resolveFileOrDirectory(appPath, repoRoot, dir, true)
	if err != nil {
		return "", err
	}

	return ResolvedFileOrDirectoryPath(path), nil
}

// ResolveValueFilePathOrUrl will inspect and resolve given file, and make sure that its final path is within the boundaries of
// the path specified in repoRoot.
//
// appPath is the path we're operating in, e.g. where a Helm chart was unpacked
// to. repoRoot is the path to the root of the repository.
//
// If either appPath or repoRoot is relative, it will be treated as relative
// to the current working directory.
//
// valueFile is the path to a value file, relative to appPath. If valueFile is
// specified as an absolute path (i.e. leading slash), it will be treated as
// relative to the repoRoot. Symlinks in any component of valueFile are
// followed, and must not leave repoRoot.
// valueFile can also be a remote URL with a protocol scheme as prefix,
// in which case the scheme must be included in the list of allowed schemes
// specified by allowedURLSchemes.
//
// Will return an error if either valueFile is outside the boundaries of the
// repoRoot or valueFile is an URL with a forbidden protocol scheme. May return
// errors for other reasons as well.
//
// resolvedPath will hold the absolute path for valueFile on success
// or set to the empty string on failure.
//
// isRemote will be set to true if valueFile is an URL using an allowed
// protocol scheme, or to false if it resolved to a local file.
func ResolveValueFilePathOrUrl(appPath, repoRoot, valueFile string, allowedURLSchemes []string) (resolvedPath ResolvedFilePath, isRemote bool, err error) { //nolint:revive //FIXME(var-naming)
	// A value file can be specified as an URL to a remote resource.
	// We only allow certain URL schemes for remote value files.
	url, err := url.Parse(valueFile)
	if err == nil {
		// If scheme is empty, it means we parsed a path only
		if url.Scheme != "" {
			if isURLSchemeAllowed(url.Scheme, allowedURLSchemes) {
				return ResolvedFilePath(valueFile), true, nil
			}
			return "", false, fmt.Errorf("the URL scheme '%s' is not allowed", url.Scheme)
		}
	}

	path, err := resolveFileOrDirectory(appPath, repoRoot, valueFile, false)
	if err != nil {
		return "", false, err
	}

	return ResolvedFilePath(path), false, nil
}

func resolveFileOrDirectory(appPath string, repoRoot string, fileOrDirectory string, allowResolveToRoot bool) (string, error) {
	// Ensure that our repository root is absolute
	absRepoPath, err := filepath.Abs(repoRoot)
	if err != nil {
		return "", resolveFailure(repoRoot, err)
	}

	// If the path to the file or directory is relative, join it with the current working directory (appPath)
	// Otherwise, join it with the repository's root
	path := fileOrDirectory
	if !filepath.IsAbs(path) {
		absWorkDir, err := filepath.Abs(appPath)
		if err != nil {
			return "", resolveFailure(repoRoot, err)
		}
		path = filepath.Join(absWorkDir, path)
	} else {
		path = filepath.Join(absRepoPath, path)
	}

	relPath, err := filepath.Rel(absRepoPath, path)
	if err != nil || !filepath.IsLocal(relPath) {
		return "", fmt.Errorf("file '%s' resolved to outside repository root", fileOrDirectory)
	}

	// os.Root follows symlinks in every path component and fails if any of them leaves the root.
	// A missing root or file has no symlink to escape through, so the lexical check above suffices.
	resolvedToRoot := relPath == "."
	root, err := os.OpenRoot(absRepoPath)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", resolveFailure(repoRoot, err)
	}
	if err == nil {
		defer utilio.Close(root)
		info, err := root.Stat(relPath)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Warnf("failed to resolve '%s' within '%s': %v", fileOrDirectory, absRepoPath, err)
			return "", fmt.Errorf("file '%s' resolved to outside repository root", fileOrDirectory)
		}
		if err == nil {
			rootInfo, err := root.Stat(".")
			if err != nil {
				return "", resolveFailure(repoRoot, err)
			}
			resolvedToRoot = os.SameFile(info, rootInfo)
		}
	}

	if resolvedToRoot && !allowResolveToRoot {
		return "", resolveFailure(path, errors.New("path resolved to repository root, which is not allowed"))
	}
	return path, nil
}
