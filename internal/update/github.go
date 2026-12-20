package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"golang.org/x/mod/semver"
)

const (
	githubRepository     = "in4pira10n/EchoGallery"
	githubLatestRelease  = "https://api.github.com/repos/" + githubRepository + "/releases/latest"
	maxGitHubPackageSize = 512 << 20
)

type githubAsset struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	Digest string `json:"digest"`
}

type githubRelease struct {
	Tag        string        `json:"tag_name"`
	Draft      bool          `json:"draft"`
	Prerelease bool          `json:"prerelease"`
	Assets     []githubAsset `json:"assets"`
}

var githubHTTPClient = &http.Client{
	Timeout: 5 * time.Minute,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" || len(via) >= 5 {
			return errors.New("invalid GitHub update redirect")
		}
		switch req.URL.Host {
		case "github.com", "release-assets.githubusercontent.com", "objects.githubusercontent.com":
			return nil
		default:
			return errors.New("unexpected GitHub update host")
		}
	},
}

func readGitHubRelease(ctx context.Context) (githubRelease, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	body, err := openGitHubUpdateURL(ctx, githubLatestRelease, "application/vnd.github+json")
	if err != nil {
		return githubRelease{}, err
	}
	defer body.Close()

	var release githubRelease
	data, err := io.ReadAll(io.LimitReader(body, 1<<20+1))
	if err != nil {
		return release, err
	}
	if len(data) > 1<<20 {
		return release, errors.New("GitHub release metadata is too large")
	}
	if err := json.Unmarshal(data, &release); err != nil {
		return release, err
	}
	if release.Draft || release.Prerelease || semver.Canonical(release.Tag) != release.Tag ||
		!semver.IsValid(release.Tag) || semver.Prerelease(release.Tag) != "" {
		return release, errors.New("GitHub release does not have a stable version tag")
	}
	return release, nil
}

func openGitHubUpdateURL(ctx context.Context, url, accept string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", accept)
	resp, err := githubHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("GitHub update request returned HTTP %d", resp.StatusCode)
	}
	return resp.Body, nil
}

func (r githubRelease) platformAsset(goos, goarch string) (githubAsset, error) {
	platform, extension := goos, ".tar.gz"
	switch goos {
	case "darwin":
		platform = "macos"
	case "windows":
		extension = ".zip"
	}
	name := fmt.Sprintf("EchoGallery_%s_%s_%s%s", platform, goarch, r.Tag, extension)
	for _, asset := range r.Assets {
		if asset.Name != name {
			continue
		}
		digest, found := strings.CutPrefix(asset.Digest, "sha256:")
		hash, err := hex.DecodeString(digest)
		if !found || err != nil || len(hash) != sha256.Size || asset.Size <= 0 || asset.Size > maxGitHubPackageSize {
			return githubAsset{}, errors.New("invalid GitHub package size or SHA-256")
		}
		return asset, nil
	}
	return githubAsset{}, fmt.Errorf("GitHub release %s has no package for %s/%s", r.Tag, goos, goarch)
}

func CheckGitHubUpdate(ctx context.Context, cfg LocalUpdateConfig, executable string) (CheckResult, error) {
	result, _, err := checkGitHubUpdate(ctx, cfg, executable)
	return result, err
}

func checkGitHubUpdate(ctx context.Context, cfg LocalUpdateConfig, executable string) (CheckResult, githubAsset, error) {
	release, err := readGitHubRelease(ctx)
	if err != nil {
		return CheckResult{}, githubAsset{}, err
	}
	return compareGitHubRelease(cfg, executable, release)
}

func compareGitHubRelease(cfg LocalUpdateConfig, executable string, release githubRelease) (CheckResult, githubAsset, error) {
	currentPath := ""
	if executable != "" {
		currentPath = canonicalPath(executable)
		cfg.Include = append(append([]string(nil), cfg.Include...), currentPath)
	}
	targets, warnings := DiscoverTargets(cfg)
	result := CheckResult{PackageVersion: release.Tag, Targets: targets, Warnings: warnings}
	for i := range result.Targets {
		target := &result.Targets[i]
		if !target.Exists {
			result.SkippedMissing++
			continue
		}
		if target.CurrentVersion == "" && target.Path == currentPath {
			target.CurrentVersion = Version
		}
		target.CurrentVersionCode = ""
		result.Compared++
		target.NeedsUpdate = semver.IsValid(target.CurrentVersion) && semver.Compare(release.Tag, target.CurrentVersion) > 0
		if target.NeedsUpdate {
			result.Updatable++
		}
	}
	if result.Updatable == 0 {
		return result, githubAsset{}, nil
	}
	asset, err := release.platformAsset(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return CheckResult{}, githubAsset{}, err
	}
	result.PackagePath = asset.Name
	result.PackageHash = asset.Digest
	result.HasUpdate = true
	if runtime.GOOS == "windows" {
		_, updaterName := binaryNames()
		for i := range result.Targets {
			target := &result.Targets[i]
			if target.NeedsUpdate {
				target.CurrentUpdater = filepath.Join(filepath.Dir(target.Path), updaterName)
			}
		}
		if err := validateWindowsUpdateTargets(replaceTargetsFromCheckResult(result)); err != nil {
			result.Blocked = true
			result.HasUpdate = false
			result.Message = err.Error()
		}
	}
	result.CheckID = checkFingerprint(cfg, result)
	return result, asset, nil
}

func StartGitHubUpdate(ctx context.Context, cfg LocalUpdateConfig, options StartOptions) (ApplyResult, error) {
	if options.ExpectedCheckID == "" {
		return ApplyResult{}, errors.New("check for updates before applying")
	}
	release, err := readGitHubRelease(ctx)
	if err != nil {
		return ApplyResult{}, err
	}
	checked, asset, err := compareGitHubRelease(cfg, options.CurrentExecutable, release)
	if err != nil {
		return ApplyResult{}, err
	}
	if !checked.HasUpdate || checked.CheckID != options.ExpectedCheckID {
		return ApplyResult{}, errors.New("GitHub release or installations changed; check again")
	}

	dir, err := os.MkdirTemp("", "echogallery-update-github-*")
	if err != nil {
		return ApplyResult{}, err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, asset.Name)
	if err := downloadGitHubPackage(ctx, checked.PackageVersion, asset, path); err != nil {
		return ApplyResult{}, err
	}
	manifest, err := readPackageManifest(path)
	if err != nil {
		return ApplyResult{}, err
	}
	if manifest.Version != checked.PackageVersion {
		return ApplyResult{}, errors.New("GitHub tag does not match package version")
	}
	prepared, cleanup, err := preparePackage(path, true)
	if err != nil {
		return ApplyResult{}, err
	}
	// Re-read installation metadata after the download. A target may have
	// changed while the package was in flight.
	result, _, err := compareGitHubRelease(cfg, options.CurrentExecutable, release)
	if err != nil || result.CheckID != checked.CheckID {
		cleanup()
		if err != nil {
			return ApplyResult{}, err
		}
		return ApplyResult{}, errors.New("installations changed during the download; check again")
	}
	result, err = comparePreparedTargets(result, prepared, true)
	if err != nil {
		cleanup()
		return ApplyResult{}, err
	}
	if result.Blocked {
		cleanup()
		return ApplyResult{}, errors.New(result.Message)
	}
	if err := ctx.Err(); err != nil {
		cleanup()
		return ApplyResult{}, err
	}
	return startPreparedUpdate(prepared, cleanup, result, options)
}

func downloadGitHubPackage(ctx context.Context, version string, asset githubAsset, path string) error {
	url := "https://github.com/" + githubRepository + "/releases/download/" + version + "/" + asset.Name
	body, err := openGitHubUpdateURL(ctx, url, "application/octet-stream")
	if err != nil {
		return err
	}
	defer body.Close()
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	hash := sha256.New()
	size, err := io.Copy(io.MultiWriter(f, hash), io.LimitReader(body, asset.Size+1))
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if size != asset.Size || !strings.EqualFold(asset.Digest, "sha256:"+hex.EncodeToString(hash.Sum(nil))) {
		return errors.New("GitHub package size or SHA-256 mismatch")
	}
	return nil
}
