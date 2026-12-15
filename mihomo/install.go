package mihomo

import (
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	defaultGitHubAPIBase = "https://api.github.com"
	mihomoReleasePath    = "/repos/MetaCubeX/mihomo/releases/latest"
	maxArchiveBytes      = 150 * 1024 * 1024 // 150 MiB
	maxBinaryBytes       = 150 * 1024 * 1024 // 150 MiB
	probeTimeout         = 3 * time.Second
)

// InstallOptions controls one-click Mihomo binary download and installation.
type InstallOptions struct {
	BaseDir     string // Required: binary is installed to <BaseDir>/bin/mihomo(.exe)
	DownloadURL string // Optional: direct .zip or .gz URL override (skips release API lookup)
	APIBaseURL  string // Optional: GitHub API base override (defaults to https://api.github.com)
	ProxyURL    string // Optional: http/https/socks5/socks5h proxy for release/download requests
	GOOS        string // Optional: target OS override (defaults to runtime.GOOS)
	GOARCH      string // Optional: target arch override (defaults to runtime.GOARCH)
}

// InstallResult reports metadata about an installed Mihomo binary.
type InstallResult struct {
	BinaryPath string `json:"binary_path"`
	Version    string `json:"version"`
	ReleaseTag string `json:"release_tag,omitempty"`
	AssetName  string `json:"asset_name,omitempty"`
	Bytes      int64  `json:"bytes"`
}

// ReleaseAsset describes one downloadable asset from a GitHub Release.
type ReleaseAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
	Size               int64  `json:"size"`
}

type githubRelease struct {
	TagName string         `json:"tag_name"`
	Name    string         `json:"name"`
	Assets  []ReleaseAsset `json:"assets"`
}

func binaryFileName(goos string) string {
	if goos == "windows" {
		return "mihomo.exe"
	}
	return "mihomo"
}

// ManagedBinaryPath returns the canonical managed binary path under baseDir.
func ManagedBinaryPath(baseDir string) string {
	return filepath.Join(baseDir, "bin", binaryFileName(runtime.GOOS))
}

// ResolveBinary searches for a usable Mihomo binary in strict priority order:
//  1. configuredPath ("configured")
//  2. <baseDir>/bin/mihomo(.exe) ("managed")
//  3. <parentOfBaseDir>/bin/mihomo(.exe) ("adjacent")
//  4. PATH lookup for "mihomo" then "clash-meta" ("path")
func ResolveBinary(baseDir, configuredPath string) (string, string) {
	if p := strings.TrimSpace(configuredPath); p != "" {
		if isUsableBinaryFile(p) {
			return filepath.Clean(p), "configured"
		}
	}

	binName := binaryFileName(runtime.GOOS)
	if b := strings.TrimSpace(baseDir); b != "" {
		managed := filepath.Join(b, "bin", binName)
		if isUsableBinaryFile(managed) {
			return filepath.Clean(managed), "managed"
		}
		parent := filepath.Dir(filepath.Clean(b))
		if parent != "" && parent != filepath.Clean(b) {
			adjacent := filepath.Join(parent, "bin", binName)
			if isUsableBinaryFile(adjacent) {
				return filepath.Clean(adjacent), "adjacent"
			}
		}
	}

	for _, name := range []string{"mihomo", "clash-meta"} {
		if found, err := exec.LookPath(name); err == nil && isUsableBinaryFile(found) {
			return filepath.Clean(found), "path"
		}
	}
	return "", ""
}

func isUsableBinaryFile(p string) bool {
	info, err := os.Stat(p)
	if err != nil || info.IsDir() || info.Size() == 0 {
		return false
	}
	if runtime.GOOS != "windows" {
		return info.Mode()&0111 != 0
	}
	return true
}

// ProbeBinaryVersion executes `binPath -v` with a 3-second timeout and minimal
// sanitized environment, returning the first non-empty output line.
func ProbeBinaryVersion(ctx context.Context, binPath string) (string, error) {
	binPath = strings.TrimSpace(binPath)
	if binPath == "" {
		return "", fmt.Errorf("binary path is empty")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	pctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	cmd := exec.CommandContext(pctx, binPath, "-v")
	cmd.Env = minimalChildEnv()
	configureProcessGroup(cmd)

	out, err := cmd.CombinedOutput()
	firstLine := firstNonEmptyLine(string(out))
	if err != nil {
		if firstLine != "" {
			return "", fmt.Errorf("probe binary version (%s -v): %w (%s)", filepath.Base(binPath), err, firstLine)
		}
		return "", fmt.Errorf("probe binary version (%s -v): %w", filepath.Base(binPath), err)
	}
	if firstLine == "" {
		return "", fmt.Errorf("probe binary version (%s -v): empty output", filepath.Base(binPath))
	}
	return firstLine, nil
}

func firstNonEmptyLine(s string) string {
	sc := bufio.NewScanner(strings.NewReader(s))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line != "" {
			return line
		}
	}
	return ""
}

// SelectReleaseAsset chooses the best Mihomo release asset for the given OS/arch.
// On amd64 it strongly prefers `-compatible` builds for broad CPU compatibility
// and avoids `-alpha`, `-go120`, and `-cgo` variants unless no better asset exists.
func SelectReleaseAsset(assets []ReleaseAsset, goos, goarch string) (ReleaseAsset, error) {
	goos = strings.ToLower(strings.TrimSpace(goos))
	goarch = strings.ToLower(strings.TrimSpace(goarch))
	if goos == "" {
		goos = runtime.GOOS
	}
	if goarch == "" {
		goarch = runtime.GOARCH
	}

	prefix := fmt.Sprintf("mihomo-%s-%s-", goos, goarch)
	preferredExt := ".gz"
	if goos == "windows" {
		preferredExt = ".zip"
	}

	var best ReleaseAsset
	bestScore := -100000
	found := false

	for _, asset := range assets {
		name := strings.ToLower(strings.TrimSpace(asset.Name))
		if name == "" || strings.TrimSpace(asset.BrowserDownloadURL) == "" {
			continue
		}
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		ext := archiveExtension(name)
		if ext != ".zip" && ext != ".gz" {
			continue
		}
		// Reject checksums, packages, and tarballs we don't unpack directly.
		if strings.HasSuffix(name, ".tar.gz") || strings.HasSuffix(name, ".sha256") ||
			strings.HasSuffix(name, ".deb") || strings.HasSuffix(name, ".rpm") ||
			strings.HasSuffix(name, ".pkg.tar.zst") {
			continue
		}

		rest := strings.TrimPrefix(name, prefix)
		rest = strings.TrimSuffix(rest, ext)

		score := 0
		if ext == preferredExt {
			score += 20
		}

		// Penalize unstable or legacy Go toolchain builds.
		if strings.Contains(rest, "alpha") {
			score -= 80
		}
		if strings.Contains(rest, "go120") || strings.Contains(rest, "go121") ||
			strings.Contains(rest, "go122") || strings.Contains(rest, "go123") {
			score -= 50
		}
		if strings.Contains(rest, "cgo") || strings.Contains(rest, "fips") {
			score -= 60
		}

		if goarch == "amd64" {
			switch {
			case strings.HasPrefix(rest, "compatible-v") || rest == "compatible":
				score += 100
			case isPlainVersionRest(rest):
				// e.g. mihomo-windows-amd64-v1.19.0.zip (rest == "v1.19.0")
				score += 80
			case strings.HasPrefix(rest, "v1-v") || rest == "v1":
				score += 60
			case strings.HasPrefix(rest, "v2-v") || rest == "v2":
				score += 40
			case strings.HasPrefix(rest, "v3-v") || rest == "v3":
				score += 20
			default:
				score += 10
			}
		} else {
			switch {
			case isPlainVersionRest(rest):
				score += 100
			case strings.HasPrefix(rest, "compatible-v") || rest == "compatible":
				score += 90
			default:
				score += 30
			}
		}

		if !found || score > bestScore {
			best = asset
			bestScore = score
			found = true
		}
	}

	if !found {
		return ReleaseAsset{}, fmt.Errorf("no compatible mihomo release asset found for %s/%s", goos, goarch)
	}
	return best, nil
}

// isPlainVersionRest returns true when rest looks like a semver tag (e.g. "v1.19.0")
// rather than an x86 microarchitecture suffix like "v3-v1.19.0".
func isPlainVersionRest(rest string) bool {
	if !strings.HasPrefix(rest, "v") {
		return false
	}
	// Release versions contain a dot right after the major number (v1.x.y),
	// whereas microarchitecture levels use a dash (v1-v1.x, v2-v1.x, v3-v1.x).
	dot := strings.IndexByte(rest, '.')
	dash := strings.IndexByte(rest, '-')
	if dot < 0 {
		return false
	}
	return dash < 0 || dot < dash
}

func archiveExtension(name string) string {
	lower := strings.ToLower(name)
	switch {
	case strings.HasSuffix(lower, ".zip"):
		return ".zip"
	case strings.HasSuffix(lower, ".gz"):
		return ".gz"
	default:
		return ""
	}
}

// InstallBinary downloads, safely extracts, verifies (`-v`), and atomically installs
// the Mihomo binary to `<opts.BaseDir>/bin/mihomo(.exe)`.
func InstallBinary(ctx context.Context, opts InstallOptions) (InstallResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	baseDir := strings.TrimSpace(opts.BaseDir)
	if baseDir == "" {
		return InstallResult{}, fmt.Errorf("install base_dir is required")
	}
	targetOS := strings.ToLower(strings.TrimSpace(opts.GOOS))
	if targetOS == "" {
		targetOS = runtime.GOOS
	}
	targetArch := strings.ToLower(strings.TrimSpace(opts.GOARCH))
	if targetArch == "" {
		targetArch = runtime.GOARCH
	}

	proxyURL, err := validateProxyURL(opts.ProxyURL)
	if err != nil {
		return InstallResult{}, fmt.Errorf("invalid install proxy: %w", err)
	}

	tr := &http.Transport{
		Proxy:                 nil,
		ForceAttemptHTTP2:     true,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		IdleConnTimeout:       60 * time.Second,
	}
	if proxyURL != nil {
		tr.Proxy = http.ProxyURL(proxyURL)
	}
	hc := &http.Client{
		Transport: tr,
		Timeout:   10 * time.Minute,
	}

	downloadURL := strings.TrimSpace(opts.DownloadURL)
	var releaseTag, assetName string

	if downloadURL == "" {
		apiBase := strings.TrimSpace(opts.APIBaseURL)
		if apiBase == "" {
			apiBase = defaultGitHubAPIBase
		}
		releaseURL := strings.TrimRight(apiBase, "/")
		if !strings.HasSuffix(releaseURL, "/releases/latest") {
			releaseURL += mihomoReleasePath
		}
		if err := validateHTTPURL(releaseURL); err != nil {
			return InstallResult{}, fmt.Errorf("invalid release API URL: %w", err)
		}

		rel, err := fetchLatestRelease(ctx, hc, releaseURL)
		if err != nil {
			return InstallResult{}, err
		}
		asset, err := SelectReleaseAsset(rel.Assets, targetOS, targetArch)
		if err != nil {
			return InstallResult{}, err
		}
		downloadURL = asset.BrowserDownloadURL
		releaseTag = rel.TagName
		assetName = asset.Name
	} else {
		if err := validateHTTPURL(downloadURL); err != nil {
			return InstallResult{}, fmt.Errorf("invalid download URL: %w", err)
		}
		if u, err := url.Parse(downloadURL); err == nil {
			assetName = path.Base(u.Path)
		}
	}

	binDir := filepath.Join(baseDir, "bin")
	if err := os.MkdirAll(binDir, 0700); err != nil {
		return InstallResult{}, fmt.Errorf("create mihomo bin dir: %w", err)
	}

	archiveFile, err := os.CreateTemp(binDir, "mihomo-download-*.tmp")
	if err != nil {
		return InstallResult{}, fmt.Errorf("create temp download file: %w", err)
	}
	archivePath := archiveFile.Name()
	defer os.Remove(archivePath)

	if err := downloadToFile(ctx, hc, downloadURL, archiveFile, maxArchiveBytes); err != nil {
		_ = archiveFile.Close()
		return InstallResult{}, err
	}
	if err := archiveFile.Close(); err != nil {
		return InstallResult{}, fmt.Errorf("close downloaded archive: %w", err)
	}

	ext := archiveExtension(assetName)
	if ext == "" {
		ext, err = sniffArchiveType(archivePath)
		if err != nil {
			return InstallResult{}, err
		}
	}

	// Create temporary destination with executable suffix so Windows can run `-v` before rename.
	tmpPattern := "mihomo-install-*"
	if runtime.GOOS == "windows" {
		tmpPattern = "mihomo-install-*.exe"
	}
	tmpBin, err := os.CreateTemp(binDir, tmpPattern)
	if err != nil {
		return InstallResult{}, fmt.Errorf("create temp binary file: %w", err)
	}
	tmpBinPath := tmpBin.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpBinPath)
		}
	}()

	var written int64
	switch ext {
	case ".zip":
		written, err = extractBinaryFromZip(archivePath, tmpBin, targetOS, maxBinaryBytes)
	case ".gz":
		written, err = extractBinaryFromGzip(archivePath, tmpBin, maxBinaryBytes)
	default:
		err = fmt.Errorf("unsupported archive format %q (expected .zip or .gz)", ext)
	}
	if err != nil {
		_ = tmpBin.Close()
		return InstallResult{}, err
	}
	if err := tmpBin.Sync(); err != nil {
		_ = tmpBin.Close()
		return InstallResult{}, fmt.Errorf("sync extracted binary: %w", err)
	}
	if err := tmpBin.Close(); err != nil {
		return InstallResult{}, fmt.Errorf("close extracted binary: %w", err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(tmpBinPath, 0755); err != nil {
			return InstallResult{}, fmt.Errorf("chmod extracted binary: %w", err)
		}
	}

	// Verify the extracted binary executes cleanly before replacing the target.
	ver, err := ProbeBinaryVersion(ctx, tmpBinPath)
	if err != nil {
		return InstallResult{}, fmt.Errorf("verify installed binary: %w", err)
	}

	targetPath := filepath.Join(binDir, binaryFileName(runtime.GOOS))
	if err := os.Rename(tmpBinPath, targetPath); err != nil {
		return InstallResult{}, fmt.Errorf("install binary to %s (stop running mihomo first if file is locked): %w", targetPath, err)
	}
	cleanupTmp = false

	return InstallResult{
		BinaryPath: targetPath,
		Version:    ver,
		ReleaseTag: releaseTag,
		AssetName:  assetName,
		Bytes:      written,
	}, nil
}

func fetchLatestRelease(ctx context.Context, hc *http.Client, releaseURL string) (*githubRelease, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, releaseURL, nil)
	if err != nil {
		return nil, fmt.Errorf("build release lookup request: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "artex-mihomo-installer")

	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("query mihomo latest release: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return nil, fmt.Errorf("read release metadata: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("query mihomo latest release returned HTTP %d", resp.StatusCode)
	}

	var rel githubRelease
	if err := json.Unmarshal(body, &rel); err != nil {
		return nil, fmt.Errorf("decode release metadata: %w", err)
	}
	if len(rel.Assets) == 0 {
		return nil, fmt.Errorf("mihomo release %q contains no downloadable assets", rel.TagName)
	}
	return &rel, nil
}

func downloadToFile(ctx context.Context, hc *http.Client, downloadURL string, dst *os.File, maxBytes int64) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return fmt.Errorf("build download request: %w", err)
	}
	req.Header.Set("User-Agent", "artex-mihomo-installer")

	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("download mihomo archive: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("download mihomo archive returned HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > maxBytes {
		return fmt.Errorf("archive size %d exceeds maximum allowed %d bytes", resp.ContentLength, maxBytes)
	}

	n, err := io.Copy(dst, io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return fmt.Errorf("write downloaded archive: %w", err)
	}
	if n > maxBytes {
		return fmt.Errorf("downloaded archive exceeded maximum allowed %d bytes", maxBytes)
	}
	if n == 0 {
		return fmt.Errorf("downloaded archive is empty")
	}
	return nil
}

func sniffArchiveType(filePath string) (string, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return "", fmt.Errorf("open archive for inspection: %w", err)
	}
	defer f.Close()

	var hdr [4]byte
	n, err := io.ReadFull(f, hdr[:])
	if err != nil && n < 2 {
		return "", fmt.Errorf("inspect archive header: %w", err)
	}
	if n >= 4 && bytes.Equal(hdr[:4], []byte{'P', 'K', 0x03, 0x04}) {
		return ".zip", nil
	}
	if n >= 2 && hdr[0] == 0x1f && hdr[1] == 0x8b {
		return ".gz", nil
	}
	return "", fmt.Errorf("unrecognized archive format (expected .zip or .gz)")
}

func extractBinaryFromZip(zipPath string, dst io.Writer, targetOS string, maxBytes int64) (int64, error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return 0, fmt.Errorf("open zip archive: %w", err)
	}
	defer zr.Close()

	// Security pass: validate every entry against zip-slip and symlink traversal before extracting.
	var candidates []*zip.File
	for _, f := range zr.File {
		if err := validateZipEntryPath(f.Name); err != nil {
			return 0, err
		}
		if f.Mode()&os.ModeSymlink != 0 {
			return 0, fmt.Errorf("zip archive rejected: symlink entry %q not permitted", f.Name)
		}
		if f.FileInfo().IsDir() {
			continue
		}
		candidates = append(candidates, f)
	}

	if len(candidates) == 0 {
		return 0, fmt.Errorf("zip archive contains no files")
	}

	chosen := selectZipBinaryEntry(candidates, targetOS)
	if chosen == nil {
		return 0, fmt.Errorf("zip archive contains no recognizable mihomo binary")
	}
	if chosen.UncompressedSize64 > uint64(maxBytes) {
		return 0, fmt.Errorf("zip entry %q size %d exceeds %d bytes limit", chosen.Name, chosen.UncompressedSize64, maxBytes)
	}

	rc, err := chosen.Open()
	if err != nil {
		return 0, fmt.Errorf("open zip entry %q: %w", chosen.Name, err)
	}
	defer rc.Close()

	n, err := io.Copy(dst, io.LimitReader(rc, maxBytes+1))
	if err != nil {
		return 0, fmt.Errorf("extract zip entry %q: %w", chosen.Name, err)
	}
	if n > maxBytes {
		return 0, fmt.Errorf("extracted binary exceeded %d bytes limit", maxBytes)
	}
	if n == 0 {
		return 0, fmt.Errorf("extracted binary %q is empty", chosen.Name)
	}
	return n, nil
}

func validateZipEntryPath(name string) error {
	if name == "" {
		return fmt.Errorf("zip-slip rejected: empty entry path")
	}
	if strings.ContainsRune(name, '\x00') {
		return fmt.Errorf("zip-slip rejected: null byte in entry %q", name)
	}
	// Normalize both POSIX and Windows separators to catch cross-platform traversal.
	normalized := strings.ReplaceAll(name, "\\", "/")
	if strings.HasPrefix(normalized, "/") {
		return fmt.Errorf("zip-slip rejected: absolute path %q", name)
	}
	if len(normalized) >= 2 && ((normalized[0] >= 'a' && normalized[0] <= 'z') || (normalized[0] >= 'A' && normalized[0] <= 'Z')) && normalized[1] == ':' {
		return fmt.Errorf("zip-slip rejected: drive-prefixed path %q", name)
	}
	for _, seg := range strings.Split(normalized, "/") {
		if seg == ".." {
			return fmt.Errorf("zip-slip rejected: path traversal in %q", name)
		}
	}
	clean := path.Clean(normalized)
	if clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
		return fmt.Errorf("zip-slip rejected: unsafe path %q", name)
	}
	return nil
}

func selectZipBinaryEntry(files []*zip.File, targetOS string) *zip.File {
	if len(files) == 1 {
		return files[0]
	}
	var fallback *zip.File
	for _, f := range files {
		base := strings.ToLower(path.Base(strings.ReplaceAll(f.Name, "\\", "/")))
		if targetOS == "windows" {
			if strings.HasSuffix(base, ".exe") && strings.Contains(base, "mihomo") {
				return f
			}
			if strings.HasSuffix(base, ".exe") && fallback == nil {
				fallback = f
			}
		} else {
			if base == "mihomo" || (strings.HasPrefix(base, "mihomo") && !isDocFile(base)) {
				return f
			}
			if !isDocFile(base) && fallback == nil {
				fallback = f
			}
		}
	}
	return fallback
}

func isDocFile(base string) bool {
	for _, ext := range []string{".txt", ".md", ".yaml", ".yml", ".json", ".license", ".sig"} {
		if strings.HasSuffix(base, ext) {
			return true
		}
	}
	return base == "license" || base == "readme"
}

func extractBinaryFromGzip(gzPath string, dst io.Writer, maxBytes int64) (int64, error) {
	f, err := os.Open(gzPath)
	if err != nil {
		return 0, fmt.Errorf("open gzip archive: %w", err)
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return 0, fmt.Errorf("read gzip stream: %w", err)
	}
	defer gz.Close()

	n, err := io.Copy(dst, io.LimitReader(gz, maxBytes+1))
	if err != nil {
		return 0, fmt.Errorf("decompress gzip binary: %w", err)
	}
	if n > maxBytes {
		return 0, fmt.Errorf("decompressed binary exceeded %d bytes limit", maxBytes)
	}
	if n == 0 {
		return 0, fmt.Errorf("decompressed gzip binary is empty")
	}
	return n, nil
}
