package upgrade

import (
	"archive/tar"
	"archive/zip"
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

	"gopkg.in/yaml.v3"

	"github.com/hryang/code-review/internal/protocol"
)

func TestParseSemVerAndCompare(t *testing.T) {
	tests := []struct {
		current string
		latest  string
		want    bool
	}{
		{"v0.1.0", "v0.2.0", true},
		{"0.1.0", "v0.1.1", true},
		{"v0.1.0", "v0.1.0", false},
		{"v0.2.0", "v0.1.0", false},
		{"v0.1.0-dev", "v0.1.0", true},
		{"v0.1.0-alpha.1", "v0.1.0-alpha.2", true},
		{"v0.1.0-alpha.2", "v0.1.0-alpha.10", true},
		{"dev", "v0.1.0", true},
		{"unknown", "v1.0.0", true},
		{"v0.1.0", "not-semver", false},
	}

	for _, tc := range tests {
		got := IsUpgradeAvailable(tc.current, tc.latest)
		if got != tc.want {
			t.Errorf("IsUpgradeAvailable(%q, %q) = %v, want %v", tc.current, tc.latest, got, tc.want)
		}
	}

	if _, ok := ParseSemVer("01.2.3"); ok {
		t.Error("expected leading zero major version to fail ParseSemVer")
	}
	if _, ok := ParseSemVer("v1.2"); ok {
		t.Error("expected two-part version to fail ParseSemVer")
	}
}

func TestRunCheckOnlySkipsArchiveDownload(t *testing.T) {
	var archiveHits atomic.Int32
	var checksumHits atomic.Int32
	const tag = "v0.2.0"
	const asset = "cr_0.2.0_linux_amd64.tar.gz"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/hryang/code-review/releases/latest":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(releaseResponse{
				TagName: tag,
				Assets: []releaseAsset{
					{Name: ChecksumsFilename, BrowserDownloadURL: "http://" + r.Host + "/dl/" + ChecksumsFilename},
					{Name: asset, BrowserDownloadURL: "http://" + r.Host + "/dl/" + asset},
				},
			})
		case "/dl/" + ChecksumsFilename:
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

	res, err := Run(t.Context(), Options{
		CurrentVersion: "v0.1.0",
		CheckOnly:      true,
		BaseURL:        srv.URL,
		HTTPClient:     srv.Client(),
		GOOS:           "linux",
		GOARCH:         "amd64",
		TargetPath:     filepath.Join(t.TempDir(), "cr"),
	})
	if err != nil {
		t.Fatalf("Run(--check) failed: %v", err)
	}
	if res.SchemaVersion != protocol.SchemaVersion {
		t.Errorf("schema_version = %d, want %d", res.SchemaVersion, protocol.SchemaVersion)
	}
	if !res.UpdateAvailable || res.Upgraded {
		t.Errorf("unexpected flags: update_available=%v upgraded=%v", res.UpdateAvailable, res.Upgraded)
	}
	if res.LatestVersion != tag || res.AssetName != asset {
		t.Errorf("unexpected metadata: latest=%q asset=%q", res.LatestVersion, res.AssetName)
	}
	if archiveHits.Load() != 0 || checksumHits.Load() != 0 {
		t.Fatalf("check mode downloaded files: archive=%d checksum=%d", archiveHits.Load(), checksumHits.Load())
	}

	// Already on latest version -> update_available false.
	resSame, err := Run(t.Context(), Options{
		CurrentVersion: tag,
		CheckOnly:      true,
		BaseURL:        srv.URL,
		HTTPClient:     srv.Client(),
		GOOS:           "linux",
		GOARCH:         "amd64",
		TargetPath:     filepath.Join(t.TempDir(), "cr"),
	})
	if err != nil {
		t.Fatalf("Run(--check same) failed: %v", err)
	}
	if resSame.UpdateAvailable || resSame.Upgraded {
		t.Errorf("expected no update for same version, got %+v", resSame)
	}
}

func TestRunUpgradeTarGzSuccessAndForceAndPinnedVersion(t *testing.T) {
	newBin := []byte("#!/bin/sh\necho new-cr-binary\n")
	archive := buildTarGz(t, map[string]tarEntry{
		"cr": {body: newBin, typeflag: tar.TypeReg, mode: 0o755},
	})
	sum := sha256Hex(archive)
	const asset = "cr_0.3.0_darwin_arm64.tar.gz"
	checksums := []byte(sum + "  " + asset + "\n")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/hryang/code-review/releases/latest",
			"/repos/hryang/code-review/releases/tags/v0.3.0":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(releaseResponse{
				TagName: "v0.3.0",
				Assets: []releaseAsset{
					{Name: ChecksumsFilename, BrowserDownloadURL: "http://" + r.Host + "/dl/" + ChecksumsFilename},
					{Name: asset, BrowserDownloadURL: "http://" + r.Host + "/dl/" + asset},
				},
			})
		case "/dl/" + ChecksumsFilename:
			_, _ = w.Write(checksums)
		case "/dl/" + asset:
			_, _ = w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	target := filepath.Join(t.TempDir(), "cr")
	if err := os.WriteFile(target, []byte("old-binary"), 0o755); err != nil { //nolint:gosec // test executable
		t.Fatalf("seed target: %v", err)
	}

	res, err := Run(t.Context(), Options{
		CurrentVersion: "v0.1.0",
		BaseURL:        srv.URL,
		HTTPClient:     srv.Client(),
		GOOS:           "darwin",
		GOARCH:         "arm64",
		TargetPath:     target,
	})
	if err != nil {
		t.Fatalf("Run(upgrade) failed: %v", err)
	}
	if !res.Upgraded || !res.UpdateAvailable || res.SHA256 != sum {
		t.Fatalf("unexpected upgrade result: %+v", res)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read upgraded binary: %v", err)
	}
	if !bytes.Equal(got, newBin) {
		t.Fatalf("upgraded binary mismatch: got %q, want %q", got, newBin)
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatalf("stat upgraded binary: %v", err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("upgraded binary mode = %o, want 0755", info.Mode().Perm())
	}

	// Idempotent skip when already at v0.3.0 without --force.
	if err = os.WriteFile(target, []byte("sentinel"), 0o755); err != nil { //nolint:gosec // test executable
		t.Fatalf("rewrite sentinel: %v", err)
	}
	skipRes, err := Run(t.Context(), Options{
		CurrentVersion: "v0.3.0",
		TargetVersion:  "v0.3.0",
		BaseURL:        srv.URL,
		HTTPClient:     srv.Client(),
		GOOS:           "darwin",
		GOARCH:         "arm64",
		TargetPath:     target,
	})
	if err != nil {
		t.Fatalf("Run(idempotent) failed: %v", err)
	}
	if skipRes.Upgraded || skipRes.UpdateAvailable {
		t.Fatalf("expected idempotent skip, got %+v", skipRes)
	}

	// --force reinstalls pinned version even when equal.
	forceRes, err := Run(t.Context(), Options{
		CurrentVersion: "v0.3.0",
		TargetVersion:  "v0.3.0",
		Force:          true,
		BaseURL:        srv.URL,
		HTTPClient:     srv.Client(),
		GOOS:           "darwin",
		GOARCH:         "arm64",
		TargetPath:     target,
	})
	if err != nil {
		t.Fatalf("Run(force) failed: %v", err)
	}
	if !forceRes.Upgraded {
		t.Fatalf("expected force upgrade to succeed, got %+v", forceRes)
	}
	afterForce, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read after force: %v", err)
	}
	if !bytes.Equal(afterForce, newBin) {
		t.Fatalf("after force mismatch: got %q, want %q", afterForce, newBin)
	}
}

func TestRunUpgradeRejectsTamperedArchiveAndMissingChecksum(t *testing.T) {
	original := []byte("original-cr-bytes-untouched")
	goodArchive := buildTarGz(t, map[string]tarEntry{
		"cr": {body: []byte("new-cr"), typeflag: tar.TypeReg, mode: 0o755},
	})
	tampered := bytes.Clone(goodArchive)
	tampered[len(tampered)-1] ^= 0xFF
	const asset = "cr_0.4.0_linux_amd64.tar.gz"

	cases := []struct {
		name      string
		checksums string
		archive   []byte
	}{
		{
			name:      "tampered_byte",
			checksums: sha256Hex(goodArchive) + "  " + asset + "\n",
			archive:   tampered,
		},
		{
			name:      "missing_entry",
			checksums: sha256Hex(goodArchive) + "  other_file.tar.gz\n",
			archive:   goodArchive,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/repos/hryang/code-review/releases/latest":
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(releaseResponse{
						TagName: "v0.4.0",
						Assets: []releaseAsset{
							{Name: ChecksumsFilename, BrowserDownloadURL: "http://" + r.Host + "/dl/" + ChecksumsFilename},
							{Name: asset, BrowserDownloadURL: "http://" + r.Host + "/dl/" + asset},
						},
					})
				case "/dl/" + ChecksumsFilename:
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

			if _, err := Run(t.Context(), Options{
				CurrentVersion: "v0.1.0",
				BaseURL:        srv.URL,
				HTTPClient:     srv.Client(),
				GOOS:           "linux",
				GOARCH:         "amd64",
				TargetPath:     target,
			}); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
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

func TestExtractRejectsZipSlipAndSymlinks(t *testing.T) {
	slipTar := buildTarGz(t, map[string]tarEntry{
		"../evil": {body: []byte("pwn"), typeflag: tar.TypeReg, mode: 0o755},
		"cr":      {body: []byte("ok"), typeflag: tar.TypeReg, mode: 0o755},
	})
	if _, err := extractBinary(slipTar, "cr_1.0.0_linux_amd64.tar.gz", "cr"); err == nil {
		t.Error("expected tar zip-slip to be rejected")
	}

	symlinkTar := buildTarGz(t, map[string]tarEntry{
		"cr": {typeflag: tar.TypeSymlink, linkname: "/etc/passwd"},
	})
	if _, err := extractBinary(symlinkTar, "cr_1.0.0_linux_amd64.tar.gz", "cr"); err == nil {
		t.Error("expected tar symlink to be rejected")
	}

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("../escape.exe")
	if err != nil {
		t.Fatalf("create zip entry: %v", err)
	}
	_, _ = w.Write([]byte("pwn"))
	if err = zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
	if _, err := extractBinary(buf.Bytes(), "cr_1.0.0_windows_amd64.zip", "cr.exe"); err == nil {
		t.Error("expected zip path traversal to be rejected")
	}
}

func TestReleaseAndPackagingConfigsValid(t *testing.T) {
	repoRoot := filepath.Join("..", "..")
	yamlFiles := []string{
		filepath.Join(repoRoot, ".goreleaser.yaml"),
		filepath.Join(repoRoot, ".github", "workflows", "ci.yml"),
		filepath.Join(repoRoot, ".github", "workflows", "release.yml"),
	}
	for _, yf := range yamlFiles {
		data, err := os.ReadFile(yf)
		if err != nil {
			t.Fatalf("read %s: %v", yf, err)
		}
		var doc map[string]any
		if err = yaml.Unmarshal(data, &doc); err != nil {
			t.Fatalf("parse YAML %s: %v", yf, err)
		}
		if len(doc) == 0 {
			t.Fatalf("YAML %s parsed empty", yf)
		}
	}

	grData, err := os.ReadFile(filepath.Join(repoRoot, ".goreleaser.yaml"))
	if err != nil {
		t.Fatalf("read .goreleaser.yaml: %v", err)
	}
	grText := string(grData)
	for _, want := range []string{"version: 2", "CGO_ENABLED=0", "darwin", "linux", "windows", "amd64", "arm64", "checksums.txt"} {
		if !strings.Contains(grText, want) {
			t.Errorf(".goreleaser.yaml missing %q", want)
		}
	}

	pkgData, err := os.ReadFile(filepath.Join(repoRoot, "packaging", "npm", "package.json"))
	if err != nil {
		t.Fatalf("read npm package.json: %v", err)
	}
	var pkg map[string]any
	if err = json.Unmarshal(pkgData, &pkg); err != nil {
		t.Fatalf("parse npm package.json: %v", err)
	}
	if _, ok := pkg["bin"]; !ok {
		t.Error("packaging/npm/package.json missing bin field")
	}
}

type tarEntry struct {
	body     []byte
	typeflag byte
	mode     int64
	linkname string
}

func buildTarGz(t *testing.T, entries map[string]tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	for name, e := range entries {
		mode := e.mode
		if mode == 0 {
			mode = 0o755
		}
		hdr := &tar.Header{
			Name:     name,
			Mode:     mode,
			Size:     int64(len(e.body)),
			Typeflag: e.typeflag,
			Linkname: e.linkname,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("write tar header %s: %v", name, err)
		}
		if len(e.body) > 0 {
			if _, err := tw.Write(e.body); err != nil {
				t.Fatalf("write tar body %s: %v", name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	return buf.Bytes()
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
