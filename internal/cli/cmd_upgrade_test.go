package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/upgrade"
)

type testRelease struct {
	TagName string             `json:"tag_name"`
	Assets  []testReleaseAsset `json:"assets"`
}

type testReleaseAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

func TestRunUpgradeCheckOnly(t *testing.T) {
	origVersion := Version
	origHook := configureUpgradeOptions
	t.Cleanup(func() {
		Version = origVersion
		configureUpgradeOptions = origHook
	})

	var archiveHits atomic.Int32
	var checksumHits atomic.Int32
	const tag = "v0.2.0"
	const asset = "cr_0.2.0_linux_amd64.tar.gz"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/" + upgrade.DefaultRepo + "/releases/latest":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(testRelease{
				TagName: tag,
				Assets: []testReleaseAsset{
					{Name: upgrade.ChecksumsFilename, BrowserDownloadURL: "http://" + r.Host + "/dl/" + upgrade.ChecksumsFilename},
					{Name: asset, BrowserDownloadURL: "http://" + r.Host + "/dl/" + asset},
				},
			})
		case "/dl/" + upgrade.ChecksumsFilename:
			checksumHits.Add(1)
			http.Error(w, "should not fetch checksums on --check", http.StatusInternalServerError)
		case "/dl/" + asset:
			archiveHits.Add(1)
			http.Error(w, "should not fetch archive on --check", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	target := filepath.Join(t.TempDir(), "cr")
	configureUpgradeOptions = func(opts *upgrade.Options) {
		opts.BaseURL = srv.URL
		opts.HTTPClient = srv.Client()
		opts.GOOS = "linux"
		opts.GOARCH = "amd64"
		opts.TargetPath = target
	}

	ctx := t.Context()

	t.Run("update available json skips download", func(t *testing.T) {
		Version = "v0.1.0"
		var stdout, stderr bytes.Buffer
		code := runUpgrade(ctx, []string{"--check", "--json"}, nil, &stdout, &stderr, nil)
		if code != protocol.ExitApproved {
			t.Fatalf("exit code = %d, want 0; stderr=%s", code, stderr.String())
		}
		if stderr.Len() != 0 {
			t.Fatalf("expected empty stderr, got %q", stderr.String())
		}
		assertUpgradeJSONKeys(t, stdout.Bytes())

		var res upgrade.Result
		if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
			t.Fatalf("invalid json: %v\nraw=%s", err, stdout.String())
		}
		if res.SchemaVersion != protocol.SchemaVersion {
			t.Errorf("schema_version = %d, want %d", res.SchemaVersion, protocol.SchemaVersion)
		}
		if res.CurrentVersion != "v0.1.0" || res.LatestVersion != tag {
			t.Errorf("versions = (%q, %q), want (v0.1.0, %s)", res.CurrentVersion, res.LatestVersion, tag)
		}
		if !res.UpdateAvailable || res.Upgraded {
			t.Errorf("flags = (update_available=%v, upgraded=%v), want (true, false)", res.UpdateAvailable, res.Upgraded)
		}
		if res.AssetName != asset || res.TargetPath != target {
			t.Errorf("asset/target = (%q, %q), want (%q, %q)", res.AssetName, res.TargetPath, asset, target)
		}
		if res.SHA256 != "" {
			t.Errorf("sha256 = %q, want empty on --check", res.SHA256)
		}
		if archiveHits.Load() != 0 || checksumHits.Load() != 0 {
			t.Fatalf("check downloaded files: archive=%d checksum=%d", archiveHits.Load(), checksumHits.Load())
		}
	})

	t.Run("update available text", func(t *testing.T) {
		Version = "v0.1.0"
		var stdout, stderr bytes.Buffer
		code := runUpgrade(ctx, []string{"--check"}, nil, &stdout, &stderr, nil)
		if code != protocol.ExitApproved {
			t.Fatalf("exit code = %d, want 0; stderr=%s", code, stderr.String())
		}
		for _, want := range []string{"Update available", "v0.1.0", tag, asset} {
			if !strings.Contains(stdout.String(), want) {
				t.Errorf("stdout %q missing %q", stdout.String(), want)
			}
		}
	})

	t.Run("already up to date json and text", func(t *testing.T) {
		Version = tag
		var stdout, stderr bytes.Buffer
		code := runUpgrade(ctx, []string{"--check", "--json"}, nil, &stdout, &stderr, nil)
		if code != protocol.ExitApproved {
			t.Fatalf("exit code = %d, want 0; stderr=%s", code, stderr.String())
		}
		var res upgrade.Result
		if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
			t.Fatalf("invalid json: %v", err)
		}
		if res.UpdateAvailable || res.Upgraded {
			t.Errorf("expected no update available, got %+v", res)
		}

		stdout.Reset()
		code = runUpgrade(ctx, []string{"--check"}, nil, &stdout, &stderr, nil)
		if code != protocol.ExitApproved {
			t.Fatalf("text exit code = %d, want 0; stderr=%s", code, stderr.String())
		}
		if !strings.Contains(stdout.String(), "already up to date") {
			t.Errorf("unexpected text output: %q", stdout.String())
		}
	})
}

func TestRunUpgradeHappyPathForcePinnedAndRepo(t *testing.T) {
	origVersion := Version
	origHook := configureUpgradeOptions
	t.Cleanup(func() {
		Version = origVersion
		configureUpgradeOptions = origHook
	})

	newBin := []byte("#!/bin/sh\necho upgraded-cr-binary\n")
	archive := buildTestTarGz(t, newBin)
	sum := testSHA256Hex(archive)
	const tag = "v0.3.0"
	const asset = "cr_0.3.0_darwin_arm64.tar.gz"
	checksums := []byte(sum + "  " + asset + "\n")

	var sawCustomRepo atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/custom/repo/releases/latest":
			sawCustomRepo.Store(true)
			fallthrough
		case "/repos/" + upgrade.DefaultRepo + "/releases/latest",
			"/repos/" + upgrade.DefaultRepo + "/releases/tags/" + tag:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(testRelease{
				TagName: tag,
				Assets: []testReleaseAsset{
					{Name: upgrade.ChecksumsFilename, BrowserDownloadURL: "http://" + r.Host + "/dl/" + upgrade.ChecksumsFilename},
					{Name: asset, BrowserDownloadURL: "http://" + r.Host + "/dl/" + asset},
				},
			})
		case "/dl/" + upgrade.ChecksumsFilename:
			_, _ = w.Write(checksums)
		case "/dl/" + asset:
			_, _ = w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	target := filepath.Join(t.TempDir(), "cr")
	if err := os.WriteFile(target, []byte("old-cr-binary"), 0o755); err != nil { //nolint:gosec // test executable
		t.Fatalf("seed target: %v", err)
	}
	configureUpgradeOptions = func(opts *upgrade.Options) {
		opts.BaseURL = srv.URL
		opts.HTTPClient = srv.Client()
		opts.GOOS = "darwin"
		opts.GOARCH = "arm64"
		opts.TargetPath = target
	}

	ctx := t.Context()

	t.Run("upgrade json replaces binary atomically with 0755", func(t *testing.T) {
		Version = "v0.1.0"
		var stdout, stderr bytes.Buffer
		code := runUpgrade(ctx, []string{"--json"}, nil, &stdout, &stderr, nil)
		if code != protocol.ExitApproved {
			t.Fatalf("exit code = %d, want 0; stderr=%s", code, stderr.String())
		}
		if stderr.Len() != 0 {
			t.Fatalf("expected empty stderr, got %q", stderr.String())
		}
		assertUpgradeJSONKeys(t, stdout.Bytes())

		var res upgrade.Result
		if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
			t.Fatalf("invalid json: %v\nraw=%s", err, stdout.String())
		}
		if !res.Upgraded || !res.UpdateAvailable {
			t.Fatalf("unexpected flags: %+v", res)
		}
		if res.SHA256 != sum || res.LatestVersion != tag || res.AssetName != asset || res.TargetPath != target {
			t.Fatalf("unexpected result: %+v", res)
		}

		got, err := os.ReadFile(target)
		if err != nil {
			t.Fatalf("read target: %v", err)
		}
		if !bytes.Equal(got, newBin) {
			t.Fatalf("binary = %q, want %q", got, newBin)
		}
		info, err := os.Stat(target)
		if err != nil {
			t.Fatalf("stat target: %v", err)
		}
		if info.Mode().Perm() != 0o755 {
			t.Fatalf("perm = %o, want 0755", info.Mode().Perm())
		}
	})

	t.Run("idempotent skip when already at version", func(t *testing.T) {
		if err := os.WriteFile(target, []byte("sentinel"), 0o755); err != nil { //nolint:gosec // test executable
			t.Fatalf("seed sentinel: %v", err)
		}
		Version = tag
		var stdout, stderr bytes.Buffer
		code := runUpgrade(ctx, []string{"--version", tag, "--json"}, nil, &stdout, &stderr, nil)
		if code != protocol.ExitApproved {
			t.Fatalf("exit code = %d, want 0; stderr=%s", code, stderr.String())
		}
		var res upgrade.Result
		if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
			t.Fatalf("invalid json: %v", err)
		}
		if res.Upgraded || res.UpdateAvailable {
			t.Fatalf("expected idempotent skip, got %+v", res)
		}
		got, err := os.ReadFile(target)
		if err != nil {
			t.Fatalf("read sentinel: %v", err)
		}
		if string(got) != "sentinel" {
			t.Fatalf("sentinel was overwritten: %q", got)
		}
	})

	t.Run("force reinstalls pinned version and prints text", func(t *testing.T) {
		Version = tag
		var stdout, stderr bytes.Buffer
		code := runUpgrade(ctx, []string{"--version", tag, "--force"}, nil, &stdout, &stderr, nil)
		if code != protocol.ExitApproved {
			t.Fatalf("exit code = %d, want 0; stderr=%s", code, stderr.String())
		}
		for _, want := range []string{"Upgraded cr", tag, target, sum} {
			if !strings.Contains(stdout.String(), want) {
				t.Errorf("stdout %q missing %q", stdout.String(), want)
			}
		}
		got, err := os.ReadFile(target)
		if err != nil {
			t.Fatalf("read after force: %v", err)
		}
		if !bytes.Equal(got, newBin) {
			t.Fatalf("binary after force = %q, want %q", got, newBin)
		}
	})

	t.Run("custom repo flag", func(t *testing.T) {
		Version = "v0.1.0"
		var stdout, stderr bytes.Buffer
		code := runUpgrade(ctx, []string{"--repo", "custom/repo", "--check", "--json"}, nil, &stdout, &stderr, nil)
		if code != protocol.ExitApproved {
			t.Fatalf("exit code = %d, want 0; stderr=%s", code, stderr.String())
		}
		if !sawCustomRepo.Load() {
			t.Fatal("expected request to /repos/custom/repo/releases/latest")
		}
	})
}

func TestRunUpgradeRejectsTamperedArchiveAndMissingChecksum(t *testing.T) {
	origVersion := Version
	origHook := configureUpgradeOptions
	t.Cleanup(func() {
		Version = origVersion
		configureUpgradeOptions = origHook
	})

	original := []byte("original-untouched-cr")
	goodArchive := buildTestTarGz(t, []byte("new-cr-binary"))
	tampered := bytes.Clone(goodArchive)
	tampered[len(tampered)-1] ^= 0xFF
	const asset = "cr_0.4.0_linux_amd64.tar.gz"

	cases := []struct {
		name      string
		checksums string
		archive   []byte
	}{
		{
			name:      "tampered byte",
			checksums: testSHA256Hex(goodArchive) + "  " + asset + "\n",
			archive:   tampered,
		},
		{
			name:      "missing checksum entry",
			checksums: testSHA256Hex(goodArchive) + "  other.tar.gz\n",
			archive:   goodArchive,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/repos/" + upgrade.DefaultRepo + "/releases/latest":
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(testRelease{
						TagName: "v0.4.0",
						Assets: []testReleaseAsset{
							{Name: upgrade.ChecksumsFilename, BrowserDownloadURL: "http://" + r.Host + "/dl/" + upgrade.ChecksumsFilename},
							{Name: asset, BrowserDownloadURL: "http://" + r.Host + "/dl/" + asset},
						},
					})
				case "/dl/" + upgrade.ChecksumsFilename:
					_, _ = w.Write([]byte(tc.checksums))
				case "/dl/" + asset:
					_, _ = w.Write(tc.archive)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			target := filepath.Join(t.TempDir(), "cr")
			if err := os.WriteFile(target, original, 0o755); err != nil { //nolint:gosec // test executable
				t.Fatalf("seed target: %v", err)
			}

			Version = "v0.1.0"
			configureUpgradeOptions = func(opts *upgrade.Options) {
				opts.BaseURL = srv.URL
				opts.HTTPClient = srv.Client()
				opts.GOOS = "linux"
				opts.GOARCH = "amd64"
				opts.TargetPath = target
			}

			var stdout, stderr bytes.Buffer
			code := runUpgrade(t.Context(), []string{"--json"}, nil, &stdout, &stderr, nil)
			if code != protocol.ExitRuntimeError {
				t.Fatalf("exit code = %d, want %d; stdout=%s stderr=%s", code, protocol.ExitRuntimeError, stdout.String(), stderr.String())
			}
			if stdout.Len() != 0 {
				t.Errorf("expected empty stdout on failure, got %q", stdout.String())
			}
			if stderr.Len() == 0 {
				t.Error("expected error message on stderr")
			}

			after, err := os.ReadFile(target)
			if err != nil {
				t.Fatalf("read target after failure: %v", err)
			}
			if !bytes.Equal(after, original) {
				t.Fatalf("original binary modified on %s: got %q, want %q", tc.name, after, original)
			}
		})
	}
}

func TestRunUpgradeErrorsAndHelp(t *testing.T) {
	origVersion := Version
	origHook := configureUpgradeOptions
	t.Cleanup(func() {
		Version = origVersion
		configureUpgradeOptions = origHook
	})

	ctx := t.Context()

	t.Run("help flags", func(t *testing.T) {
		for _, flagArg := range []string{"-h", "--help"} {
			var stdout, stderr bytes.Buffer
			code := runUpgrade(ctx, []string{flagArg}, nil, &stdout, &stderr, nil)
			if code != protocol.ExitApproved {
				t.Fatalf("runUpgrade(%s) exit code = %d, want 0; stderr=%s", flagArg, code, stderr.String())
			}
			if !strings.Contains(stdout.String(), "cr upgrade") {
				t.Errorf("runUpgrade(%s) help = %q, missing usage", flagArg, stdout.String())
			}
			if stderr.Len() != 0 {
				t.Errorf("runUpgrade(%s) unexpected stderr = %q", flagArg, stderr.String())
			}
		}
	})

	t.Run("invalid flag and unexpected arg", func(t *testing.T) {
		cases := [][]string{
			{"--bogus"},
			{"positional"},
		}
		for _, args := range cases {
			var stdout, stderr bytes.Buffer
			code := runUpgrade(ctx, args, nil, &stdout, &stderr, nil)
			if code != protocol.ExitRuntimeError {
				t.Fatalf("runUpgrade(%v) exit code = %d, want %d", args, code, protocol.ExitRuntimeError)
			}
			if stdout.Len() != 0 {
				t.Errorf("runUpgrade(%v) expected empty stdout, got %q", args, stdout.String())
			}
			if stderr.Len() == 0 {
				t.Errorf("runUpgrade(%v) expected error on stderr", args)
			}
		}
	})

	t.Run("api error returns exit 1", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		}))
		defer srv.Close()

		Version = "v0.1.0"
		configureUpgradeOptions = func(opts *upgrade.Options) {
			opts.BaseURL = srv.URL
			opts.HTTPClient = srv.Client()
			opts.TargetPath = filepath.Join(t.TempDir(), "cr")
		}

		var stdout, stderr bytes.Buffer
		code := runUpgrade(ctx, []string{"--check"}, nil, &stdout, &stderr, nil)
		if code != protocol.ExitRuntimeError {
			t.Fatalf("exit code = %d, want %d", code, protocol.ExitRuntimeError)
		}
		if stderr.Len() == 0 {
			t.Error("expected API error on stderr")
		}
	})
}

func assertUpgradeJSONKeys(t *testing.T, data []byte) {
	t.Helper()
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("invalid json: %v\nraw=%s", err, string(data))
	}
	wantKeys := []string{
		"schema_version",
		"current_version",
		"latest_version",
		"update_available",
		"upgraded",
		"target_path",
		"asset_name",
		"sha256",
	}
	if len(raw) != len(wantKeys) {
		t.Fatalf("json keys = %v, want exactly %v", raw, wantKeys)
	}
	for _, k := range wantKeys {
		if _, ok := raw[k]; !ok {
			t.Errorf("missing key %q in %s", k, string(data))
		}
	}
}

func buildTestTarGz(t *testing.T, body []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	hdr := &tar.Header{
		Name:     "cr",
		Mode:     0o755,
		Size:     int64(len(body)),
		Typeflag: tar.TypeReg,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatalf("write tar header: %v", err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatalf("write tar body: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	return buf.Bytes()
}

func testSHA256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
