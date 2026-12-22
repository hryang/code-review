package upgrade

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/hryang/code-review/internal/protocol"
)

const (
	// DefaultRepo is the canonical GitHub repository slug for cr releases.
	DefaultRepo = "hryang/code-review"
	// DefaultAPIBaseURL is the default GitHub REST API origin.
	DefaultAPIBaseURL = "https://api.github.com"
	// DefaultMetadataTimeout bounds release metadata requests.
	DefaultMetadataTimeout = 15 * time.Second
	// DefaultDownloadTimeout bounds checksum and archive downloads.
	DefaultDownloadTimeout = 120 * time.Second
	// MaxChecksumsBytes caps downloaded checksums.txt size at 1 MiB.
	MaxChecksumsBytes int64 = 1 << 20
	// MaxArchiveBytes caps downloaded archive and extracted binary size at 100 MiB.
	MaxArchiveBytes int64 = 100 << 20
	// ChecksumsFilename is the release checksum manifest name.
	ChecksumsFilename = "checksums.txt"

	osWindows      = "windows"
	binaryUnix     = "cr"
	binaryWindows  = "cr.exe"
	userAgentValue = "cr-upgrade"
)

// Options configures a release check or self-upgrade run.
type Options struct {
	Repo           string
	CurrentVersion string
	TargetVersion  string
	CheckOnly      bool
	Force          bool
	BaseURL        string
	HTTPClient     *http.Client
	GOOS           string
	GOARCH         string
	TargetPath     string
}

// Result is the structured JSON contract returned by cr upgrade --json
// (docs/protocol-and-config-schema.md §4.7).
type Result struct {
	SchemaVersion   int    `json:"schema_version"`
	CurrentVersion  string `json:"current_version"`
	LatestVersion   string `json:"latest_version"`
	UpdateAvailable bool   `json:"update_available"`
	Upgraded        bool   `json:"upgraded"`
	TargetPath      string `json:"target_path"`
	AssetName       string `json:"asset_name"`
	SHA256          string `json:"sha256"`
}

type releaseResponse struct {
	TagName string         `json:"tag_name"`
	Assets  []releaseAsset `json:"assets"`
}

type releaseAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

// AssetName returns the expected GoReleaser archive filename for a version and platform.
func AssetName(version, goos, goarch string) string {
	ver := strings.TrimPrefix(strings.TrimSpace(version), "v")
	ext := ".tar.gz"
	if goos == osWindows {
		ext = ".zip"
	}
	return fmt.Sprintf("cr_%s_%s_%s%s", ver, goos, goarch, ext)
}

// BinaryName returns the executable filename for the given GOOS.
func BinaryName(goos string) string {
	if goos == osWindows {
		return binaryWindows
	}
	return binaryUnix
}

// Run checks for a release and, unless CheckOnly is true or already up to date
// without Force, downloads, verifies SHA-256, safely extracts, and atomically
// replaces the target binary.
func Run(ctx context.Context, opts Options) (Result, error) { //nolint:gocritic // public API passes Options by value
	resolved, err := normalizeOptions(opts)
	if err != nil {
		return Result{}, err
	}

	release, err := fetchRelease(ctx, resolved)
	if err != nil {
		return Result{}, err
	}
	if strings.TrimSpace(release.TagName) == "" {
		return Result{}, errors.New("release metadata missing tag_name")
	}

	latestVersion := strings.TrimSpace(release.TagName)
	if _, ok := ParseSemVer(latestVersion); !ok {
		return Result{}, fmt.Errorf("release tag %q is not a valid semver", latestVersion)
	}

	assetName := AssetName(latestVersion, resolved.GOOS, resolved.GOARCH)
	updateAvailable := IsUpgradeAvailable(resolved.CurrentVersion, latestVersion)

	res := Result{
		SchemaVersion:   protocol.SchemaVersion,
		CurrentVersion:  resolved.CurrentVersion,
		LatestVersion:   latestVersion,
		UpdateAvailable: updateAvailable,
		Upgraded:        false,
		TargetPath:      resolved.TargetPath,
		AssetName:       assetName,
	}

	if resolved.CheckOnly {
		return res, nil
	}
	if !resolved.Force && !updateAvailable {
		return res, nil
	}

	digest, archiveBytes, err := downloadVerifiedArchive(ctx, resolved, release, assetName)
	if err != nil {
		return Result{}, err
	}

	binaryBytes, err := extractBinary(archiveBytes, assetName, BinaryName(resolved.GOOS))
	if err != nil {
		return Result{}, err
	}

	if err := atomicWriteExecutable(resolved.TargetPath, binaryBytes); err != nil {
		return Result{}, err
	}

	res.Upgraded = true
	res.SHA256 = digest
	return res, nil
}

func normalizeOptions(opts Options) (Options, error) { //nolint:gocritic // helper mirrors public Options value
	if strings.TrimSpace(opts.Repo) == "" {
		opts.Repo = DefaultRepo
	}
	if err := validateRepo(opts.Repo); err != nil {
		return Options{}, err
	}
	if opts.GOOS == "" {
		opts.GOOS = runtime.GOOS
	}
	if opts.GOARCH == "" {
		opts.GOARCH = runtime.GOARCH
	}
	if opts.BaseURL == "" {
		opts.BaseURL = DefaultAPIBaseURL
	}
	if err := validateHTTPURL(opts.BaseURL); err != nil {
		return Options{}, fmt.Errorf("invalid base URL: %w", err)
	}
	if opts.TargetVersion != "" {
		tag := normalizeTag(opts.TargetVersion)
		if _, ok := ParseSemVer(tag); !ok {
			return Options{}, fmt.Errorf("invalid target version %q", opts.TargetVersion)
		}
		opts.TargetVersion = tag
	}
	if opts.TargetPath == "" {
		exe, err := os.Executable()
		if err != nil {
			return Options{}, fmt.Errorf("resolve executable path: %w", err)
		}
		opts.TargetPath = exe
	}
	return opts, nil
}

func validateRepo(repo string) error {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return fmt.Errorf("invalid repo %q (expected owner/name)", repo)
	}
	if owner == ".." || name == ".." || strings.ContainsAny(repo, " \t\r\n?#") {
		return fmt.Errorf("invalid repo %q", repo)
	}
	return nil
}

func validateHTTPURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return fmt.Errorf("unsupported URL scheme %q", u.Scheme)
	}
	if u.Host == "" {
		return errors.New("URL host is empty")
	}
	return nil
}

func fetchRelease(ctx context.Context, opts Options) (releaseResponse, error) { //nolint:gocritic // internal helper
	base := strings.TrimRight(opts.BaseURL, "/")
	endpoint := fmt.Sprintf("%s/repos/%s/releases/latest", base, opts.Repo)
	if opts.TargetVersion != "" {
		endpoint = fmt.Sprintf("%s/repos/%s/releases/tags/%s", base, opts.Repo, url.PathEscape(opts.TargetVersion))
	}

	reqCtx, cancel := context.WithTimeout(ctx, DefaultMetadataTimeout)
	defer cancel()

	body, err := httpGetLimited(reqCtx, opts.HTTPClient, endpoint, MaxChecksumsBytes, "application/vnd.github+json")
	if err != nil {
		return releaseResponse{}, fmt.Errorf("fetch release metadata: %w", err)
	}

	var release releaseResponse
	if err := json.Unmarshal(body, &release); err != nil {
		return releaseResponse{}, fmt.Errorf("parse release metadata: %w", err)
	}
	return release, nil
}

func downloadVerifiedArchive(ctx context.Context, opts Options, release releaseResponse, assetName string) (string, []byte, error) { //nolint:gocritic // internal helper
	checksumsURL, err := findAssetURL(release, ChecksumsFilename)
	if err != nil {
		return "", nil, err
	}
	archiveURL, err := findAssetURL(release, assetName)
	if err != nil {
		return "", nil, err
	}

	dlCtx, cancel := context.WithTimeout(ctx, DefaultDownloadTimeout)
	defer cancel()

	checksumsBytes, err := httpGetLimited(dlCtx, opts.HTTPClient, checksumsURL, MaxChecksumsBytes, "application/octet-stream")
	if err != nil {
		return "", nil, fmt.Errorf("download %s: %w", ChecksumsFilename, err)
	}

	archiveBytes, err := httpGetLimited(dlCtx, opts.HTTPClient, archiveURL, MaxArchiveBytes, "application/octet-stream")
	if err != nil {
		return "", nil, fmt.Errorf("download %s: %w", assetName, err)
	}

	digest, err := VerifySHA256(archiveBytes, checksumsBytes, assetName)
	if err != nil {
		return "", nil, err
	}
	return digest, archiveBytes, nil
}

func findAssetURL(release releaseResponse, name string) (string, error) {
	for _, asset := range release.Assets {
		if asset.Name != name {
			continue
		}
		if err := validateHTTPURL(asset.BrowserDownloadURL); err != nil {
			return "", fmt.Errorf("invalid download URL for %s: %w", name, err)
		}
		return asset.BrowserDownloadURL, nil
	}
	return "", fmt.Errorf("release %s missing asset %s", release.TagName, name)
}

func httpGetLimited(ctx context.Context, client *http.Client, endpoint string, maxBytes int64, accept string) ([]byte, error) {
	if err := validateHTTPURL(endpoint); err != nil {
		return nil, err
	}
	if client == nil {
		client = &http.Client{}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, http.NoBody)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", userAgentValue)

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected HTTP status %d", resp.StatusCode)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("response exceeds %d byte limit", maxBytes)
	}
	return data, nil
}

// VerifySHA256 checks archiveBytes against the exact filename entry in checksumsData.
// It returns the verified lowercase SHA-256 hex digest.
func VerifySHA256(archiveBytes, checksumsData []byte, assetName string) (string, error) {
	expected, err := lookupChecksum(checksumsData, assetName)
	if err != nil {
		return "", err
	}

	sum := sha256.Sum256(archiveBytes)
	actual := hex.EncodeToString(sum[:])
	if subtle.ConstantTimeCompare([]byte(actual), []byte(expected)) != 1 {
		return "", fmt.Errorf("sha256 mismatch for %s: got %s, want %s", assetName, actual, expected)
	}
	return actual, nil
}

func lookupChecksum(checksumsData []byte, assetName string) (string, error) {
	for line := range strings.SplitSeq(string(checksumsData), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) < 2 {
			continue
		}
		digest := strings.ToLower(fields[0])
		name := strings.TrimPrefix(fields[1], "*")
		if name != assetName {
			continue
		}
		if len(digest) != sha256.Size*2 {
			return "", fmt.Errorf("invalid sha256 digest length for %s", assetName)
		}
		if _, err := hex.DecodeString(digest); err != nil {
			return "", fmt.Errorf("invalid sha256 digest for %s: %w", assetName, err)
		}
		return digest, nil
	}
	return "", fmt.Errorf("%s missing entry for %s", ChecksumsFilename, assetName)
}

func extractBinary(archiveBytes []byte, assetName, targetBinary string) ([]byte, error) {
	if strings.HasSuffix(assetName, ".zip") {
		return extractFromZip(archiveBytes, targetBinary)
	}
	if strings.HasSuffix(assetName, ".tar.gz") {
		return extractFromTarGz(archiveBytes, targetBinary)
	}
	return nil, fmt.Errorf("unsupported archive format for %s", assetName)
}

func extractFromTarGz(archiveBytes []byte, targetBinary string) ([]byte, error) {
	gr, err := gzip.NewReader(bytes.NewReader(archiveBytes))
	if err != nil {
		return nil, fmt.Errorf("open gzip archive: %w", err)
	}
	defer func() { _ = gr.Close() }()

	tr := tar.NewReader(io.LimitReader(gr, MaxArchiveBytes+1))
	var found []byte
	var matched bool

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read tar entry: %w", err)
		}
		if hdr == nil {
			continue
		}

		cleanName, err := validateArchiveEntryPath(hdr.Name)
		if err != nil {
			return nil, err
		}
		if hdr.Typeflag == tar.TypeSymlink || hdr.Typeflag == tar.TypeLink {
			return nil, fmt.Errorf("archive contains disallowed link entry %q", hdr.Name)
		}
		if hdr.Typeflag != tar.TypeReg || !matchesBinaryEntry(cleanName, targetBinary) {
			continue
		}
		if matched {
			return nil, fmt.Errorf("archive contains multiple %s entries", targetBinary)
		}

		data, err := readBoundedBinary(tr, targetBinary)
		if err != nil {
			return nil, err
		}
		found = data
		matched = true
	}

	if !matched {
		return nil, fmt.Errorf("archive missing binary %s", targetBinary)
	}
	return found, nil
}

func extractFromZip(archiveBytes []byte, targetBinary string) ([]byte, error) {
	zr, err := zip.NewReader(bytes.NewReader(archiveBytes), int64(len(archiveBytes)))
	if err != nil {
		return nil, fmt.Errorf("open zip archive: %w", err)
	}

	var found []byte
	var matched bool

	for _, f := range zr.File {
		if f == nil {
			continue
		}
		cleanName, err := validateArchiveEntryPath(f.Name)
		if err != nil {
			return nil, err
		}
		if f.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("archive contains disallowed symlink %q", f.Name)
		}
		if f.FileInfo().IsDir() || !matchesBinaryEntry(cleanName, targetBinary) {
			continue
		}
		if matched {
			return nil, fmt.Errorf("archive contains multiple %s entries", targetBinary)
		}

		data, err := readZipEntry(f, targetBinary)
		if err != nil {
			return nil, err
		}
		found = data
		matched = true
	}

	if !matched {
		return nil, fmt.Errorf("archive missing binary %s", targetBinary)
	}
	return found, nil
}

func readZipEntry(f *zip.File, targetBinary string) ([]byte, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, fmt.Errorf("open zip entry %s: %w", targetBinary, err)
	}
	defer func() { _ = rc.Close() }()
	return readBoundedBinary(rc, targetBinary)
}

func readBoundedBinary(r io.Reader, targetBinary string) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, MaxArchiveBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s from archive: %w", targetBinary, err)
	}
	if int64(len(data)) > MaxArchiveBytes {
		return nil, fmt.Errorf("extracted %s exceeds %d byte limit", targetBinary, MaxArchiveBytes)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("extracted %s is empty", targetBinary)
	}
	return data, nil
}

func validateArchiveEntryPath(raw string) (string, error) {
	if raw == "" {
		return "", errors.New("archive contains empty entry name")
	}
	norm := strings.ReplaceAll(raw, "\\", "/")
	if strings.HasPrefix(norm, "/") {
		return "", fmt.Errorf("archive entry %q uses absolute path", raw)
	}
	if len(norm) >= 2 && norm[1] == ':' && ((norm[0] >= 'a' && norm[0] <= 'z') || (norm[0] >= 'A' && norm[0] <= 'Z')) {
		return "", fmt.Errorf("archive entry %q uses drive path", raw)
	}
	for seg := range strings.SplitSeq(norm, "/") {
		if seg == ".." {
			return "", fmt.Errorf("archive entry %q escapes extraction root", raw)
		}
	}
	clean := path.Clean(strings.TrimSuffix(norm, "/"))
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("archive entry %q escapes extraction root", raw)
	}
	return clean, nil
}

func matchesBinaryEntry(cleanName, targetBinary string) bool {
	if cleanName == targetBinary {
		return true
	}
	dir, base := path.Split(cleanName)
	if base != targetBinary {
		return false
	}
	dir = strings.TrimSuffix(dir, "/")
	return dir != "" && !strings.Contains(dir, "/")
}

func atomicWriteExecutable(targetPath string, data []byte) error {
	if len(data) == 0 {
		return errors.New("refusing to write empty binary")
	}
	info, err := os.Stat(targetPath)
	if err == nil && info.IsDir() {
		return fmt.Errorf("target path %q is a directory", targetPath)
	}

	dir := filepath.Dir(targetPath)
	tmp, err := os.CreateTemp(dir, ".cr-upgrade-*")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	tmpPath := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err = tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp binary: %w", err)
	}
	if err = tmp.Chmod(0o755); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp binary: %w", err)
	}
	if err = tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp binary: %w", err)
	}
	if err = tmp.Close(); err != nil {
		return fmt.Errorf("close temp binary: %w", err)
	}
	if err = os.Rename(tmpPath, targetPath); err != nil {
		return fmt.Errorf("replace %s: %w", targetPath, err)
	}
	committed = true
	return nil
}
