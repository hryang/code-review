package upgrade

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestInstallScriptSyntaxAndOfflineInstall(t *testing.T) {
	if runtime.GOOS == osWindows {
		t.Skip("POSIX install.sh test skipped on windows")
	}

	scriptPath, err := filepath.Abs(filepath.Join("..", "..", "scripts", "install.sh"))
	if err != nil {
		t.Fatalf("resolve install.sh: %v", err)
	}

	syntaxCmd := exec.CommandContext(t.Context(), "sh", "-n", scriptPath)
	var out []byte
	out, err = syntaxCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("sh -n install.sh failed: %v\n%s", err, out)
	}

	const tag = "v1.2.3"
	asset := AssetName(tag, runtime.GOOS, runtime.GOARCH)
	wantBin := []byte("#!/bin/sh\necho installed-cr\n")
	goodArchive := buildTarGz(t, map[string]tarEntry{
		"cr": {body: wantBin, typeflag: tar.TypeReg, mode: 0o755},
	})
	goodChecksums := sha256Hex(goodArchive) + "  " + asset + "\n"

	t.Run("success", func(t *testing.T) {
		srv := newInstallServer(t, tag, asset, goodArchive, goodChecksums)
		defer srv.Close()

		installDir := filepath.Join(t.TempDir(), "bin")
		cmd := exec.CommandContext(t.Context(), "sh", scriptPath)
		cmd.Env = append(os.Environ(),
			"CR_BASE_URL="+srv.URL,
			"CR_INSTALL_DIR="+installDir,
			"CR_REPO="+DefaultRepo,
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("install.sh failed: %v\n%s", err, out)
		}
		if !strings.Contains(string(out), "cr skill setup") {
			t.Errorf("install.sh output missing 'cr skill setup' hint: %s", out)
		}

		target := filepath.Join(installDir, "cr")
		got, err := os.ReadFile(target)
		if err != nil {
			t.Fatalf("read installed binary: %v", err)
		}
		if !bytes.Equal(got, wantBin) {
			t.Fatalf("installed binary mismatch: got %q, want %q", got, wantBin)
		}
		info, err := os.Stat(target)
		if err != nil {
			t.Fatalf("stat installed binary: %v", err)
		}
		if info.Mode().Perm()&0o111 == 0 {
			t.Fatalf("installed binary not executable: mode %o", info.Mode().Perm())
		}
	})

	t.Run("checksum_mismatch_rejected", func(t *testing.T) {
		tampered := bytes.Clone(goodArchive)
		tampered[len(tampered)-1] ^= 0xFF
		srv := newInstallServer(t, tag, asset, tampered, goodChecksums)
		defer srv.Close()

		installDir := filepath.Join(t.TempDir(), "bin")
		cmd := exec.CommandContext(t.Context(), "sh", scriptPath)
		cmd.Env = append(os.Environ(),
			"CR_BASE_URL="+srv.URL,
			"CR_INSTALL_DIR="+installDir,
			"CR_REPO="+DefaultRepo,
		)
		if out, err := cmd.CombinedOutput(); err == nil {
			t.Fatalf("expected install.sh to reject tampered archive, output:\n%s", out)
		}
		if _, err := os.Stat(filepath.Join(installDir, "cr")); !os.IsNotExist(err) {
			t.Fatalf("expected no binary installed on checksum failure, stat err=%v", err)
		}
	})
}

func newInstallServer(t *testing.T, tag, asset string, archive []byte, checksums string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/" + DefaultRepo + "/releases/latest":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(releaseResponse{TagName: tag})
		case "/" + DefaultRepo + "/releases/download/" + tag + "/" + ChecksumsFilename:
			_, _ = w.Write([]byte(checksums))
		case "/" + DefaultRepo + "/releases/download/" + tag + "/" + asset:
			_, _ = w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))
}
