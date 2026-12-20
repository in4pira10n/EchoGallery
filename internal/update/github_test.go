package update

import (
	"encoding/json"
	"io"
	"net/http"
	"runtime"
	"strings"
	"testing"
)

type githubTestTransport func(*http.Request) (*http.Response, error)

func (f githubTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestGitHubCheckUsesStableVersionAndDoesNotDownload(t *testing.T) {
	const releaseTag = "v3.1.1"
	var assets []githubAsset
	for _, suffix := range []string{
		"windows_amd64_" + releaseTag + ".zip",
		"macos_arm64_" + releaseTag + ".tar.gz",
		"macos_amd64_" + releaseTag + ".tar.gz",
		"linux_arm64_" + releaseTag + ".tar.gz",
		"linux_amd64_" + releaseTag + ".tar.gz",
	} {
		assets = append(assets, githubAsset{Name: "EchoGallery_" + suffix, Size: 1024, Digest: "sha256:" + strings.Repeat("ab", 32)})
	}
	release := githubRelease{Tag: releaseTag, Assets: assets}
	client := githubHTTPClient
	t.Cleanup(func() { githubHTTPClient = client })
	requests := 0
	githubHTTPClient = &http.Client{Transport: githubTestTransport(func(req *http.Request) (*http.Response, error) {
		requests++
		if req.URL.String() != githubLatestRelease {
			t.Fatalf("unexpected request for %s", req.URL)
		}
		payload, err := json.Marshal(release)
		if err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(payload)))}, nil
	})}
	current := fixtureInstall(t, t.TempDir(), releaseTag, releaseTag+"build202601010000")
	if check, err := CheckGitHubUpdate(t.Context(), LocalUpdateConfig{}, current); err != nil || check.HasUpdate {
		t.Fatalf("same version should not update: %+v, %v", check, err)
	}

	older := fixtureInstall(t, t.TempDir(), "v3.1.0")
	check, err := CheckGitHubUpdate(t.Context(), LocalUpdateConfig{Include: []string{current}}, older)
	if err != nil || !check.HasUpdate || check.Updatable != 1 || check.CheckID == "" {
		t.Fatalf("expected only the older installation to update: %+v, %v", check, err)
	}
	asset, err := release.platformAsset(runtime.GOOS, runtime.GOARCH)
	if err != nil || check.PackagePath != asset.Name || requests != 2 {
		t.Fatalf("expected a platform asset from metadata only: %+v, %v, %d requests", check, err, requests)
	}

	// A newly published release invalidates the confirmation before downloading.
	release.Tag = "v3.1.2"
	release.Assets = nil
	for _, asset := range assets {
		asset.Name = strings.Replace(asset.Name, releaseTag, release.Tag, 1)
		release.Assets = append(release.Assets, asset)
	}
	_, err = StartGitHubUpdate(t.Context(), LocalUpdateConfig{Include: []string{current}}, StartOptions{
		CurrentExecutable: older, ExpectedCheckID: check.CheckID,
	})
	if err == nil || !strings.Contains(err.Error(), "check again") || requests != 3 {
		t.Fatalf("expected stale confirmation to fail before download: %v, %d requests", err, requests)
	}
}
