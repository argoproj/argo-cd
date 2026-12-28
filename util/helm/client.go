package helm

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"

	executil "github.com/argoproj/argo-cd/v3/util/exec"

	"github.com/argoproj/pkg/v2/sync"
	godigest "github.com/opencontainers/go-digest"
	log "github.com/sirupsen/logrus"
	"gopkg.in/yaml.v2"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
	"oras.land/oras-go/v2/registry/remote/credentials"

	"github.com/argoproj/argo-cd/v3/common"
	"github.com/argoproj/argo-cd/v3/util/cache"
	utilio "github.com/argoproj/argo-cd/v3/util/io"
	"github.com/argoproj/argo-cd/v3/util/io/files"
	"github.com/argoproj/argo-cd/v3/util/proxy"
)

var (
	globalLock = sync.NewKeyLock()
	indexLock  = sync.NewKeyLock()

	ErrOCINotEnabled = errors.New("could not perform the action when oci is not enabled")
)

const (
	// ProvenanceSuffix is what Helm appends to a chart archive's name for its provenance file.
	// ExtractChart (WithProvenance) and oci.Client.Extract also save a chart's .prov next to the
	// extracted directory under that name, and its archive digest under ChartDigestSuffix.
	ProvenanceSuffix  = ".prov"
	ChartDigestSuffix = ".chart-digest"
	// MaxProvenanceSize bounds a saved .prov; real ones are a few KiB.
	MaxProvenanceSize = 1 << 20
)

// ChartProvenance returns the archive digest and the .prov path saved next to a chart extracted to
// extractedPath. chartDigest is empty when none was saved, such as for an OCI artifact that is not
// a Helm chart. The .prov may not exist: Helm only warns when it cannot download one.
func ChartProvenance(extractedPath string) (chartDigest, provPath string, err error) {
	// Read through an os.Root, as the directory also holds extracted archive content.
	root, err := os.OpenRoot(filepath.Dir(extractedPath))
	if err != nil {
		return "", "", err
	}
	defer root.Close()
	d, err := root.ReadFile(filepath.Base(extractedPath) + ChartDigestSuffix)
	if errors.Is(err, fs.ErrNotExist) {
		return "", "", nil
	} else if err != nil {
		return "", "", err
	}
	return string(d), extractedPath + ProvenanceSuffix, nil
}

// SaveChartDigest saves the archive digest of a chart extracted to extractedPath, for ChartProvenance.
func SaveChartDigest(extractedPath, chartDigest string) error {
	return saveNextTo(extractedPath, ChartDigestSuffix, strings.NewReader(chartDigest))
}

// SaveChartProvenance saves the .prov of a chart extracted to extractedPath, for ChartProvenance.
// It writes at most one byte more than MaxProvenanceSize, enough for readers to reject it.
func SaveChartProvenance(extractedPath string, prov io.Reader) error {
	return saveNextTo(extractedPath, ProvenanceSuffix, io.LimitReader(prov, MaxProvenanceSize+1))
}

// saveNextTo writes extractedPath+suffix. The directory also holds extracted archive content, so the
// file is created exclusively inside an os.Root: an existing file or symlink fails with fs.ErrExist.
func saveNextTo(extractedPath, suffix string, r io.Reader) error {
	root, err := os.OpenRoot(filepath.Dir(extractedPath))
	if err != nil {
		return err
	}
	defer root.Close()
	f, err := root.OpenFile(filepath.Base(extractedPath)+suffix, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, r)
	return errors.Join(err, f.Close())
}

// userAgentTransport wraps an http.RoundTripper to add User-Agent header to all requests
type userAgentTransport struct {
	Transport http.RoundTripper
	UserAgent string
}

// RoundTrip implements the http.RoundTripper interface
func (t *userAgentTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req.Header.Set("User-Agent", t.UserAgent)
	return t.Transport.RoundTrip(req)
}

type indexCache interface {
	SetHelmIndex(repo string, indexData []byte) error
	GetHelmIndex(repo string, indexData *[]byte) error
}

type Client interface {
	CleanChartCache(chart string, version string) error
	ExtractChart(ctx context.Context, chart string, version string, passCredentials bool, manifestMaxExtractedSize int64, disableManifestMaxExtractedSize bool) (string, utilio.Closer, error)
	GetIndex(ctx context.Context, noCache bool, maxIndexSize int64) (*Index, error)
	GetTags(ctx context.Context, chart string, noCache bool) ([]string, error)
	TestHelmOCI(ctx context.Context) (bool, error)
}

type ClientOpts func(c *nativeHelmChart)

func WithIndexCache(indexCache indexCache) ClientOpts {
	return func(c *nativeHelmChart) {
		c.indexCache = indexCache
	}
}

func WithChartPaths(chartPaths utilio.TempPaths) ClientOpts {
	return func(c *nativeHelmChart) {
		c.chartCachePaths = chartPaths
	}
}

// WithUserAgent sets a custom User-Agent string for HTTP requests.
// If not set, a default User-Agent will be generated automatically.
func WithUserAgent(userAgent string) ClientOpts {
	return func(c *nativeHelmChart) {
		c.customUserAgent = userAgent
	}
}

// WithPlainHTTP configures the client to use plain HTTP instead of HTTPS for OCI registry operations.
func WithPlainHTTP() ClientOpts {
	return func(c *nativeHelmChart) {
		c.plainHTTP = true
	}
}

func NewClient(repoURL string, creds Creds, enableOci bool, proxy string, noProxy string, opts ...ClientOpts) Client {
	return NewClientWithLock(repoURL, creds, globalLock, enableOci, proxy, noProxy, opts...)
}

func NewClientWithLock(repoURL string, creds Creds, repoLock sync.KeyLock, enableOci bool, proxy string, noProxy string, opts ...ClientOpts) Client {
	c := &nativeHelmChart{
		repoURL:         repoURL,
		creds:           creds,
		repoLock:        repoLock,
		enableOci:       enableOci,
		proxy:           proxy,
		noProxy:         noProxy,
		chartCachePaths: utilio.NewRandomizedTempPaths(os.TempDir()),
	}
	for i := range opts {
		opts[i](c)
	}
	return c
}

// WithProvenance makes ExtractChart also download the chart's .prov file.
func WithProvenance() ClientOpts {
	return func(c *nativeHelmChart) {
		c.withProvenance = true
	}
}

// WithHelmChartCacheExpiration sets the cache expiration duration for chart cache.
func WithHelmChartCacheExpiration(helmChartCacheExpiration time.Duration) ClientOpts {
	return func(c *nativeHelmChart) {
		c.helmChartCacheExpiration = helmChartCacheExpiration
	}
}

var _ Client = &nativeHelmChart{}

type nativeHelmChart struct {
	chartCachePaths          utilio.TempPaths
	repoURL                  string
	creds                    Creds
	repoLock                 sync.KeyLock
	enableOci                bool
	plainHTTP                bool
	indexCache               indexCache
	proxy                    string
	noProxy                  string
	customUserAgent          string        // Custom User-Agent string (optional)
	helmChartCacheExpiration time.Duration // Cache expiration for chart cache
	withProvenance           bool
}

// getUserAgent returns the User-Agent string to use for HTTP requests.
// If a custom User-Agent is set, it will be used; otherwise, a default will be generated.
func (c *nativeHelmChart) getUserAgent() string {
	if c.customUserAgent != "" {
		return c.customUserAgent
	}

	// Default User-Agent with version and platform info
	version := common.GetVersion()
	return fmt.Sprintf("argocd-repo-server/%s (%s)", version.Version, version.Platform)
}

func fileExist(filePath string) (bool, error) {
	if _, err := os.Stat(filePath); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("error checking file existence for %s: %w", filePath, err)
	}
	return true, nil
}

func (c *nativeHelmChart) CleanChartCache(chart string, version string) error {
	cachePath, err := c.getCachedChartPath(chart, version)
	if err != nil {
		return fmt.Errorf("error getting cached chart path: %w", err)
	}

	// ExtractChart reads and extracts the cached archive while holding this key lock.
	// Acquire it here as well so a hard refresh cannot delete the archive mid-extraction.
	c.repoLock.Lock(cachePath)
	defer c.repoLock.Unlock(cachePath)

	if err := errors.Join(os.RemoveAll(cachePath), os.RemoveAll(cachePath+ProvenanceSuffix)); err != nil {
		return fmt.Errorf("error removing chart cache at %s: %w", cachePath, err)
	}
	return nil
}

func untarChart(ctx context.Context, tempDir string, archivePath string, manifestMaxExtractedSize int64, disableManifestMaxExtractedSize bool) error {
	if disableManifestMaxExtractedSize {
		cmd := exec.CommandContext(ctx, "tar", "-zxvf", archivePath)
		cmd.Dir = tempDir
		_, err := executil.Run(cmd)
		if err != nil {
			return fmt.Errorf("error executing tar command: %w", err)
		}
		return nil
	}
	reader, err := os.Open(archivePath)
	if err != nil {
		return fmt.Errorf("error opening chart archive %s: %w", archivePath, err)
	}
	defer func() { _ = reader.Close() }()
	return files.Untgz(tempDir, reader, manifestMaxExtractedSize, false)
}

// chartArchiveValidity is the outcome of checkChartArchive. The
// inconclusive outcome matters: validation that was interrupted (cancelled
// context) or stopped by its size budget says nothing about whether the
// archive is corrupt, so it must not be treated as corruption.
type chartArchiveValidity int

const (
	chartArchiveValid chartArchiveValidity = iota
	chartArchiveInvalid
	chartArchiveInconclusive
)

// checkChartArchive reports whether the file at archivePath is a readable
// gzip-compressed tar archive. It only reads the archive; it does not extract
// it, so a conclusive failure means the archive itself is corrupt (empty, not
// gzip, truncated, ...), as opposed to an extraction failure caused by
// something external such as a transient write error, the extracted-size
// limit or a cancelled context. It works the same for the GNU tar extraction
// path, whose errors do not distinguish those cases.
//
// Validation is bounded so that checking an archive extraction already
// rejected cannot decompress without limit: ctx cancellation stops it, and
// when maxExtractedSize is positive at most that many decompressed bytes are
// read (the same budget extraction was given; a non-positive value means the
// size limit is disabled, as it is for extraction). Exceeding the budget is
// inconclusive, not corruption: a valid chart larger than the limit is
// exactly the case that must not be evicted from the cache.
var errChartArchiveValidationBudget = errors.New("chart archive validation budget exceeded")

// boundedArchiveReader stops validation when ctx is cancelled or more than
// the budgeted number of decompressed bytes would be read. When limited is
// false there is no size bound (the extracted-size limit is disabled), but
// ctx is still honoured. Exceeding the budget is sticky: tar readers may
// discard the error from a read that filled their buffer (io.ReadFull does),
// so callers must also check exceeded, and later reads keep failing instead
// of silently becoming unlimited.
type boundedArchiveReader struct {
	ctx      context.Context
	r        io.Reader
	budget   int64
	limited  bool
	exceeded bool
}

func (b *boundedArchiveReader) Read(p []byte) (int, error) {
	if err := b.ctx.Err(); err != nil {
		return 0, err
	}
	if b.exceeded {
		return 0, errChartArchiveValidationBudget
	}
	if b.limited && b.budget < int64(len(p)) {
		// Read one byte past the budget so an archive that ends exactly at
		// the budget still validates conclusively. Comparing before adding
		// keeps a math.MaxInt64 budget from overflowing.
		p = p[:b.budget+1]
	}
	n, err := b.r.Read(p)
	if b.limited {
		if int64(n) > b.budget {
			b.exceeded = true
			b.budget = 0
			return n, errChartArchiveValidationBudget
		}
		b.budget -= int64(n)
	}
	return n, err
}

// unsafeChartEntry reports whether a tar entry would be rejected by the
// extractor for escaping the destination: an absolute or parent-escaping
// entry name, or a symlink/hardlink target that is absolute or resolves
// outside the archive root.
func unsafeChartEntry(header *tar.Header) bool {
	escapes := func(name string) bool {
		cleaned := path.Clean(name)
		return path.IsAbs(cleaned) || cleaned == ".." || strings.HasPrefix(cleaned, "../")
	}
	if escapes(header.Name) {
		return true
	}
	if header.Typeflag == tar.TypeSymlink || header.Typeflag == tar.TypeLink {
		if path.IsAbs(header.Linkname) {
			return true
		}
		return escapes(path.Join(path.Dir(header.Name), header.Linkname))
	}
	return false
}

func checkChartArchive(ctx context.Context, archivePath string, maxExtractedSize int64) chartArchiveValidity {
	archive, err := os.Open(archivePath)
	if err != nil {
		// A local failure to open the file (descriptor exhaustion, a
		// permission change, ...) says nothing about the archive contents,
		// so it must not be treated as corruption and evict a valid chart.
		return chartArchiveInconclusive
	}
	defer func() { _ = archive.Close() }()

	gzReader, err := gzip.NewReader(archive)
	if err != nil {
		var pathErr *fs.PathError
		if ctx.Err() != nil || errors.As(err, &pathErr) {
			// Cancellation or a local read failure says nothing about the
			// archive contents.
			return chartArchiveInconclusive
		}
		if errors.Is(err, gzip.ErrHeader) {
			// Go rejects a gzip FNAME of 512 bytes or more that GNU tar
			// accepts, so a header error on a file that at least carries
			// the gzip magic may be a usable archive the configured
			// extractor handles; do not evict it on this evidence. A
			// non-gzip body (an HTML error page, say) has no magic and
			// stays conclusively invalid below.
			if _, seekErr := archive.Seek(0, io.SeekStart); seekErr == nil {
				magic := make([]byte, 2)
				if _, readErr := io.ReadFull(archive, magic); readErr == nil &&
					magic[0] == 0x1f && magic[1] == 0x8b {
					return chartArchiveInconclusive
				}
			}
		}
		return chartArchiveInvalid
	}
	defer func() { _ = gzReader.Close() }()

	bounded := &boundedArchiveReader{ctx: ctx, r: gzReader, budget: maxExtractedSize, limited: maxExtractedSize > 0}
	classify := func(err error) chartArchiveValidity {
		var pathErr *fs.PathError
		if bounded.exceeded || errors.Is(err, errChartArchiveValidationBudget) ||
			ctx.Err() != nil || errors.As(err, &pathErr) {
			// A local read failure (EIO, descriptor exhaustion, ...) is
			// returned unchanged through gzip and tar; it is not evidence
			// the archive is corrupt. Malformed data has no *fs.PathError.
			return chartArchiveInconclusive
		}
		return chartArchiveInvalid
	}

	tarReader := tar.NewReader(bounded)
	// Logical entry sizes are budgeted separately from the decompressed
	// stream above: tar.Reader generates sparse-file holes above the
	// bounded reader, so draining an entry can do work proportional to
	// its logical size without touching that reader. Checking the header
	// size up front and draining in chunks keeps both the budget and
	// cancellation effective.
	logicalRemaining := maxExtractedSize
	drain := make([]byte, 32*1024)
	for {
		header, err := tarReader.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return classify(err)
		}
		if unsafeChartEntry(header) {
			// Extraction rejects escaping names and links, so an archive
			// carrying one can never be used; caching it would keep
			// serving the rejection after the repository fixes it.
			return chartArchiveInvalid
		}
		if maxExtractedSize > 0 {
			if header.Size > logicalRemaining {
				return chartArchiveInconclusive
			}
			logicalRemaining -= header.Size
		}
		for {
			if ctx.Err() != nil {
				return chartArchiveInconclusive
			}
			_, err := tarReader.Read(drain)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return classify(err)
			}
		}
	}
	// Read the gzip trailer as well so a bad checksum or a truncated stream
	// after the last tar entry is still caught.
	if _, err := io.Copy(io.Discard, bounded); err != nil {
		return classify(err)
	}
	if bounded.exceeded {
		return chartArchiveInconclusive
	}
	return chartArchiveValid
}

func (c *nativeHelmChart) ExtractChart(ctx context.Context, chart string, version string, passCredentials bool, manifestMaxExtractedSize int64, disableManifestMaxExtractedSize bool) (string, utilio.Closer, error) {
	// always use Helm V3 since we don't have chart content to determine correct Helm version
	helmCmd, err := NewCmdWithVersion("", c.enableOci, c.proxy, c.noProxy)
	if err != nil {
		return "", nil, fmt.Errorf("error creating Helm command: %w", err)
	}
	defer helmCmd.Close()

	// throw away temp directory that stores extracted chart and should be deleted as soon as no longer needed by returned closer
	tempDir, err := files.CreateTempDir(os.TempDir())
	if err != nil {
		return "", nil, fmt.Errorf("error creating temporary directory: %w", err)
	}

	cachedChartPath, err := c.getCachedChartPath(chart, version)
	if err != nil {
		_ = os.RemoveAll(tempDir)
		return "", nil, fmt.Errorf("error getting cached chart path: %w", err)
	}

	c.repoLock.Lock(cachedChartPath)
	defer c.repoLock.Unlock(cachedChartPath)

	// check if chart tar is already downloaded
	exists, err := fileExist(cachedChartPath)
	if err != nil {
		_ = os.RemoveAll(tempDir)
		return "", nil, fmt.Errorf("error checking existence of cached chart path: %w", err)
	}

	// if chart tar exists, check if it is expired based on cache expiration duration configuration.
	if exists && c.helmChartCacheExpiration > 0 {
		info, err := os.Stat(cachedChartPath)
		if err != nil {
			log.WithFields(log.Fields{
				"path": cachedChartPath,
				"err":  err,
			}).Warn("error checking cached Helm chart; removing cached archive")
			_ = os.RemoveAll(cachedChartPath)
			exists = false
		} else if time.Since(info.ModTime()) > c.helmChartCacheExpiration {
			if err := os.RemoveAll(cachedChartPath); err != nil {
				_ = os.RemoveAll(tempDir)
				return "", nil, fmt.Errorf(
					"error removing expired cached chart: %w",
					err,
				)
			}
			exists = false
		}
	}

	// A chart cached without its .prov is pulled again: it may have been cached before provenance
	// was wanted, or Helm may have failed to download the .prov, which it only warns about.
	if exists && c.withProvenance {
		exists, err = fileExist(cachedChartPath + ProvenanceSuffix)
		if err != nil {
			_ = os.RemoveAll(tempDir)
			return "", nil, err
		}
	}

	if !exists {
		// create empty temp directory to extract chart from the registry
		tempDest, err := files.CreateTempDir(os.TempDir())
		if err != nil {
			_ = os.RemoveAll(tempDir)
			return "", nil, fmt.Errorf("error creating temporary destination directory: %w", err)
		}
		defer func() { _ = os.RemoveAll(tempDest) }()

		if c.enableOci {
			helmPassword, err := c.creds.GetPassword()
			if err != nil {
				return "", nil, fmt.Errorf("failed to get password for helm registry: %w", err)
			}
			if helmPassword != "" && c.creds.GetUsername() != "" {
				_, err = helmCmd.RegistryLogin(ctx, c.repoURL, c.creds, c.plainHTTP)
				if err != nil {
					_ = os.RemoveAll(tempDir)
					return "", nil, fmt.Errorf("error logging into OCI registry: %w", err)
				}

				defer func() {
					_, _ = helmCmd.RegistryLogout(c.repoURL, c.creds)
				}()
			}

			// 'helm pull' ensures that chart is downloaded into temp directory
			_, err = helmCmd.PullOCI(c.repoURL, chart, version, tempDest, c.creds, c.plainHTTP, c.withProvenance)
			if err != nil {
				_ = os.RemoveAll(tempDir)
				return "", nil, fmt.Errorf("error pulling OCI chart: %w", err)
			}
		} else {
			_, err = helmCmd.Fetch(c.repoURL, chart, version, tempDest, c.creds, passCredentials, c.withProvenance)
			if err != nil {
				_ = os.RemoveAll(tempDir)
				return "", nil, fmt.Errorf("error fetching chart: %w", err)
			}
		}

		// 'helm pull/fetch' downloads the chart into a tgz file in tempDest. It is
		// only moved to the cache once it is known to be usable (see below), so a
		// bad download never replaces a valid cached archive.
		infos, err := os.ReadDir(tempDest)
		if err != nil {
			return "", nil, fmt.Errorf("error reading directory %s: %w", tempDest, err)
		}
		var chartFiles []string
		var provenanceFilePath string
		for _, info := range infos {
			if c.withProvenance && strings.HasSuffix(info.Name(), ProvenanceSuffix) {
				provenanceFilePath = filepath.Join(tempDest, info.Name())
				continue
			}
			chartFiles = append(chartFiles, info.Name())
		}
		if len(chartFiles) != 1 {
			_ = os.RemoveAll(tempDir)
			return "", nil, fmt.Errorf("expected 1 file, found %v", len(chartFiles))
		}

		chartFilePath := filepath.Join(tempDest, chartFiles[0])
		cacheDownloadedChart := func() error {
			// Drop any stale provenance before replacing the archive, so a
			// failure part-way through cannot leave the new archive beside
			// the previous chart's provenance.
			_ = os.RemoveAll(cachedChartPath + ProvenanceSuffix)
			if err := os.Rename(chartFilePath, cachedChartPath); err != nil {
				return fmt.Errorf("error renaming file from %s to %s: %w", chartFilePath, cachedChartPath, err)
			}
			if provenanceFilePath != "" {
				if err := os.Rename(provenanceFilePath, cachedChartPath+ProvenanceSuffix); err != nil {
					return fmt.Errorf("error moving provenance file: %w", err)
				}
			} else {
				_ = os.RemoveAll(cachedChartPath + ProvenanceSuffix)
			}
			return nil
		}

		// Extract the downloaded archive before caching it: an archive that
		// cannot be extracted because it is corrupt (for example a repository
		// briefly serving an empty file, which 'helm pull' accepts when the
		// index entry has no digest) must not enter the cache, or later calls
		// would keep failing on it until the cache expires even after the
		// repository recovers.
		if err := untarChart(ctx, tempDir, chartFilePath, manifestMaxExtractedSize, disableManifestMaxExtractedSize); err != nil {
			validationBudget := manifestMaxExtractedSize
			if disableManifestMaxExtractedSize {
				validationBudget = 0
			}
			if checkChartArchive(ctx, chartFilePath, validationBudget) != chartArchiveInvalid {
				// The archive is not conclusively corrupt; extraction failed for an
				// external reason (extracted-size limit, transient write error,
				// cancelled context), or validation itself stopped at the same
				// extracted-size budget and could not decide. Cache it anyway so
				// the chart is not downloaded again on every refresh; if it does
				// turn out to be corrupt, the already-cached path evicts it on the
				// next call.
				if cacheErr := cacheDownloadedChart(); cacheErr != nil {
					log.WithFields(log.Fields{
						"chart":   chart,
						"version": version,
						"err":     cacheErr,
					}).Warn("error caching downloaded Helm chart archive")
				}
			} else {
				log.WithFields(log.Fields{
					"chart":   chart,
					"version": version,
					"err":     err,
				}).Warn("not caching invalid Helm chart archive")
			}
			_ = os.RemoveAll(tempDir)
			return "", nil, fmt.Errorf("error untarring chart: %w", err)
		}

		if err := cacheDownloadedChart(); err != nil {
			_ = os.RemoveAll(tempDir)
			return "", nil, err
		}
	} else if err := untarChart(ctx, tempDir, cachedChartPath, manifestMaxExtractedSize, disableManifestMaxExtractedSize); err != nil {
		// An already cached archive (cached before this check existed, or by an
		// older version) is only evicted when the archive itself is corrupt.
		// Extraction can also fail for external reasons -- a transient write
		// error, the extracted-size limit, a cancelled context, including on
		// the GNU tar path -- and a valid cached chart must survive those.
		validationBudget := manifestMaxExtractedSize
		if disableManifestMaxExtractedSize {
			validationBudget = 0
		}
		if checkChartArchive(ctx, cachedChartPath, validationBudget) == chartArchiveInvalid {
			log.WithFields(log.Fields{
				"chart":   chart,
				"version": version,
				"path":    cachedChartPath,
				"err":     err,
			}).Warn("evicting invalid cached Helm chart archive")
			_ = os.RemoveAll(cachedChartPath)
			_ = os.RemoveAll(cachedChartPath + ProvenanceSuffix)
		}
		_ = os.RemoveAll(tempDir)
		return "", nil, fmt.Errorf("error untarring chart: %w", err)
	}

	extractedPath := path.Join(tempDir, normalizeChartName(chart))
	if c.withProvenance {
		// Saved while holding the cache lock, so they describe the archive that was just extracted
		// even if the cache is replaced before they are verified. Anything the archive put under
		// those names, such as a symlink, makes this fail.
		chartFile, err := os.Open(cachedChartPath)
		if err != nil {
			_ = os.RemoveAll(tempDir)
			return "", nil, fmt.Errorf("error opening cached chart: %w", err)
		}
		defer chartFile.Close()
		chartDigest, err := godigest.SHA256.FromReader(chartFile)
		if err == nil {
			err = SaveChartDigest(extractedPath, chartDigest.String())
		}
		if err == nil {
			var prov *os.File
			if prov, err = os.Open(cachedChartPath + ProvenanceSuffix); err == nil {
				defer prov.Close()
				err = SaveChartProvenance(extractedPath, prov)
			} else if errors.Is(err, fs.ErrNotExist) {
				// Nothing to save, but the archive must not supply one either.
				if _, err = os.Lstat(extractedPath + ProvenanceSuffix); errors.Is(err, fs.ErrNotExist) {
					err = nil
				} else if err == nil {
					err = fs.ErrExist
				}
			}
		}
		if errors.Is(err, fs.ErrExist) {
			err = errors.New("chart archive contains a file named like its provenance or digest")
		}
		if err != nil {
			_ = os.RemoveAll(tempDir)
			return "", nil, fmt.Errorf("error saving chart provenance: %w", err)
		}
	}
	return extractedPath, utilio.NewCloser(func() error {
		return os.RemoveAll(tempDir)
	}), nil
}

func (c *nativeHelmChart) GetIndex(ctx context.Context, noCache bool, maxIndexSize int64) (*Index, error) {
	indexLock.Lock(c.repoURL)
	defer indexLock.Unlock(c.repoURL)

	var data []byte
	if !noCache && c.indexCache != nil {
		if err := c.indexCache.GetHelmIndex(c.repoURL, &data); err != nil && !errors.Is(err, cache.ErrCacheMiss) {
			log.Warnf("Failed to load index cache for repo: %s: %v", c.repoURL, err)
		}
	}

	if len(data) == 0 {
		start := time.Now()
		var err error
		data, err = c.loadRepoIndex(ctx, maxIndexSize)
		if err != nil {
			return nil, fmt.Errorf("error loading repo index: %w", err)
		}
		log.WithFields(log.Fields{"seconds": time.Since(start).Seconds()}).Info("took to get index")

		if c.indexCache != nil {
			if err := c.indexCache.SetHelmIndex(c.repoURL, data); err != nil {
				log.Warnf("Failed to store index cache for repo: %s: %v", c.repoURL, err)
			}
		}
	}

	index := &Index{}
	err := yaml.NewDecoder(bytes.NewBuffer(data)).Decode(index)
	if err != nil {
		return nil, fmt.Errorf("error decoding index: %w", err)
	}

	return index, nil
}

func (c *nativeHelmChart) TestHelmOCI(ctx context.Context) (bool, error) {
	start := time.Now()

	tmpDir, err := os.MkdirTemp("", "helm")
	if err != nil {
		return false, fmt.Errorf("error creating temporary directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	helmCmd, err := NewCmdWithVersion(tmpDir, c.enableOci, c.proxy, c.noProxy)
	if err != nil {
		return false, fmt.Errorf("error creating Helm command: %w", err)
	}
	defer helmCmd.Close()

	// Looks like there is no good way to test access to OCI repo if credentials are not provided
	// just assume it is accessible
	helmPassword, err := c.creds.GetPassword()
	if err != nil {
		return false, fmt.Errorf("failed to get password for helm registry: %w", err)
	}
	if c.creds.GetUsername() != "" && helmPassword != "" {
		_, err = helmCmd.RegistryLogin(ctx, c.repoURL, c.creds, c.plainHTTP)
		if err != nil {
			return false, fmt.Errorf("error logging into OCI registry: %w", err)
		}
		defer func() {
			_, _ = helmCmd.RegistryLogout(c.repoURL, c.creds)
		}()

		log.WithFields(log.Fields{"seconds": time.Since(start).Seconds()}).Info("took to test helm oci repository")
	}
	return true, nil
}

func (c *nativeHelmChart) loadRepoIndex(ctx context.Context, maxIndexSize int64) ([]byte, error) {
	indexURL, err := getIndexURL(c.repoURL)
	if err != nil {
		return nil, fmt.Errorf("error getting index URL: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, indexURL, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("error creating HTTP request: %w", err)
	}

	// Set User-Agent header to comply with robot policies
	req.Header.Set("User-Agent", c.getUserAgent())

	helmPassword, err := c.creds.GetPassword()
	if err != nil {
		return nil, fmt.Errorf("failed to get password for helm registry: %w", err)
	}
	if c.creds.GetUsername() != "" || helmPassword != "" {
		// only basic supported
		req.SetBasicAuth(c.creds.GetUsername(), helmPassword)
	}

	tlsConf, err := newTLSConfig(c.creds)
	if err != nil {
		return nil, fmt.Errorf("error creating TLS config: %w", err)
	}

	tr := &http.Transport{
		Proxy:             proxy.GetCallback(c.proxy, c.noProxy),
		TLSClientConfig:   tlsConf,
		DisableKeepAlives: true,
		ForceAttemptHTTP2: true,
	}
	client := http.Client{Transport: tr}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("error making HTTP request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, errors.New("failed to get index: " + resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxIndexSize))
}

func newTLSConfig(creds Creds) (*tls.Config, error) {
	tlsConfig := &tls.Config{InsecureSkipVerify: creds.GetInsecureSkipVerify()}

	if creds.GetCAPath() != "" {
		caData, err := os.ReadFile(creds.GetCAPath())
		if err != nil {
			return nil, fmt.Errorf("error reading CA file %s: %w", creds.GetCAPath(), err)
		}
		caCertPool := x509.NewCertPool()
		caCertPool.AppendCertsFromPEM(caData)
		tlsConfig.RootCAs = caCertPool
	}

	// If a client cert & key is provided then configure TLS config accordingly.
	if len(creds.GetCertData()) > 0 && len(creds.GetKeyData()) > 0 {
		cert, err := tls.X509KeyPair(creds.GetCertData(), creds.GetKeyData())
		if err != nil {
			return nil, fmt.Errorf("error creating X509 key pair: %w", err)
		}
		tlsConfig.Certificates = []tls.Certificate{cert}
	}
	//nolint:staticcheck
	tlsConfig.BuildNameToCertificate()

	return tlsConfig, nil
}

// Normalize a chart name for file system use, that is, if chart name is foo/bar/baz, returns the last component as chart name.
func normalizeChartName(chart string) string {
	_, nc := path.Split(chart)
	// We do not want to return the empty string or something else related to filesystem access
	// Instead, return original string
	if nc == "" || nc == "." || nc == ".." {
		return chart
	}
	return nc
}

func (c *nativeHelmChart) getCachedChartPath(chart string, version string) (string, error) {
	keyData, err := json.Marshal(map[string]string{"url": c.repoURL, "chart": chart, "version": version})
	if err != nil {
		return "", fmt.Errorf("error marshaling cache key data: %w", err)
	}
	return c.chartCachePaths.GetPath(string(keyData))
}

// Ensures that given OCI registries URL does not have protocol
func IsHelmOciRepo(repoURL string) bool {
	if repoURL == "" || strings.Contains(repoURL, "://") {
		return false
	}
	// A scheme-less registry reference such as "demo.goharbor.io:8080" or
	// "192.168.100.150:1843" cannot be parsed as a URL on its own, so prepend a
	// dummy scheme and require a host, the same way oras-go validates a registry
	// (registry.Reference.ValidateRegistry).
	parsed, err := url.ParseRequestURI("dummy://" + repoURL)
	return err == nil && parsed.Host != ""
}

func getIndexURL(rawURL string) (string, error) {
	indexFile := "index.yaml"
	repoURL, err := url.Parse(rawURL)
	if err != nil {
		return "", fmt.Errorf("error parsing repository URL: %w", err)
	}
	repoURL.Path = path.Join(repoURL.Path, indexFile)
	repoURL.RawPath = path.Join(repoURL.RawPath, indexFile)
	return repoURL.String(), nil
}

func (c *nativeHelmChart) GetTags(ctx context.Context, chart string, noCache bool) ([]string, error) {
	if !c.enableOci {
		return nil, ErrOCINotEnabled
	}

	tagsURL := strings.Replace(fmt.Sprintf("%s/%s", c.repoURL, chart), "https://", "", 1)
	indexLock.Lock(tagsURL)
	defer indexLock.Unlock(tagsURL)

	var data []byte
	if !noCache && c.indexCache != nil {
		if err := c.indexCache.GetHelmIndex(tagsURL, &data); err != nil && !errors.Is(err, cache.ErrCacheMiss) {
			log.Warnf("Failed to load index cache for repo: %s: %v", tagsURL, err)
		}
	}

	type entriesStruct struct {
		Tags []string
	}

	entries := &entriesStruct{}
	if len(data) == 0 {
		start := time.Now()
		repo, err := remote.NewRepository(tagsURL)
		if err != nil {
			return nil, fmt.Errorf("failed to initialize repository: %w", err)
		}
		repo.PlainHTTP = c.plainHTTP
		tlsConf, err := newTLSConfig(c.creds)
		if err != nil {
			return nil, fmt.Errorf("failed setup tlsConfig: %w", err)
		}

		// Create base transport with TLS config and proxy
		baseTransport := &http.Transport{
			Proxy:             proxy.GetCallback(c.proxy, c.noProxy),
			TLSClientConfig:   tlsConf,
			DisableKeepAlives: true,
			ForceAttemptHTTP2: true,
		}

		// Wrap transport to add User-Agent header to all requests
		client := &http.Client{
			Transport: &userAgentTransport{
				Transport: baseTransport,
				UserAgent: c.getUserAgent(),
			},
		}

		repoHost, _, _ := strings.Cut(tagsURL, "/")

		helmPassword, err := c.creds.GetPassword()
		if err != nil {
			return nil, fmt.Errorf("failed to get password for helm registry: %w", err)
		}
		credential := auth.StaticCredential(repoHost, auth.Credential{
			Username: c.creds.GetUsername(),
			Password: helmPassword,
		})

		// Try to fallback to the environment config, but we shouldn't error if the file is not set
		if c.creds.GetUsername() == "" && helmPassword == "" {
			store, _ := credentials.NewStoreFromDocker(credentials.StoreOptions{})
			if store != nil {
				credential = credentials.Credential(store)
			}
		}

		repo.Client = &auth.Client{
			Client:     client,
			Cache:      nil,
			Credential: credential,
		}

		err = repo.Tags(ctx, "", func(tagsResult []string) error {
			for _, tag := range tagsResult {
				// By convention: Change underscore (_) back to plus (+) to get valid SemVer
				convertedTag := strings.ReplaceAll(tag, "_", "+")
				entries.Tags = append(entries.Tags, convertedTag)
			}

			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("failed to get tags: %w", err)
		}
		log.WithFields(
			log.Fields{"seconds": time.Since(start).Seconds(), "chart": chart, "repo": c.repoURL},
		).Info("took to get tags")

		if c.indexCache != nil {
			cacheData, err := json.Marshal(entries)
			if err != nil {
				return nil, fmt.Errorf("failed to encode tags: %w", err)
			}
			if err := c.indexCache.SetHelmIndex(tagsURL, cacheData); err != nil {
				log.Warnf("Failed to store tags list cache for repo: %s: %v", tagsURL, err)
			}
		}
	} else {
		err := json.Unmarshal(data, entries)
		if err != nil {
			return nil, fmt.Errorf("failed to decode tags: %w", err)
		}
	}

	return entries.Tags, nil
}
