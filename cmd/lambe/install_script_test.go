package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestInstallScriptReleaseResolution(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl not available")
	}
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skipf("unsupported OS %s", runtime.GOOS)
	}
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		t.Skipf("unsupported arch %s", runtime.GOARCH)
	}

	scriptPath, err := filepath.Abs(filepath.Join("..", "..", "scripts", "install.sh"))
	if err != nil {
		t.Fatal(err)
	}
	archiveName := fmt.Sprintf("lambe_0.15.1_%s_%s.tar.gz", runtime.GOOS, runtime.GOARCH)
	archiveBytes := buildTestTarGz(t, "lambe", "#!/bin/sh\necho 'lambe v0.15.1'\n")
	sum := sha256.Sum256(archiveBytes)
	checksums := fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), archiveName)

	cases := []struct {
		name           string
		apiStatus      int
		apiBody        string
		redirectStatus int
		env            map[string]string
		wantErr        bool
		wantOut        string
		checkReq       func(t *testing.T, apiHits, latestHits int, authHeader string)
	}{
		{
			name:           "api_success",
			apiStatus:      http.StatusOK,
			apiBody:        `{"tag_name": "v0.15.1"}`,
			redirectStatus: http.StatusFound,
			wantOut:        "lambe v0.15.1",
			checkReq: func(t *testing.T, apiHits, latestHits int, _ string) {
				t.Helper()
				if apiHits != 1 || latestHits != 0 {
					t.Errorf("apiHits=%d latestHits=%d, want 1 and 0", apiHits, latestHits)
				}
			},
		},
		{
			name:           "api_403_falls_back_to_releases_redirect",
			apiStatus:      http.StatusForbidden,
			apiBody:        `{"message":"API rate limit exceeded"}`,
			redirectStatus: http.StatusFound,
			wantOut:        "lambe v0.15.1",
			checkReq: func(t *testing.T, apiHits, latestHits int, _ string) {
				t.Helper()
				if apiHits != 1 || latestHits != 1 {
					t.Errorf("apiHits=%d latestHits=%d, want 1 and 1", apiHits, latestHits)
				}
			},
		},
		{
			name:           "github_token_sent_to_api",
			apiStatus:      http.StatusOK,
			apiBody:        `{"tag_name": "v0.15.1"}`,
			redirectStatus: http.StatusFound,
			env:            map[string]string{"GITHUB_TOKEN": "test-token"},
			wantOut:        "lambe v0.15.1",
			checkReq: func(t *testing.T, _ int, _ int, authHeader string) {
				t.Helper()
				if authHeader != "Bearer test-token" {
					t.Errorf("Authorization = %q, want %q", authHeader, "Bearer test-token")
				}
			},
		},
		{
			name:           "both_api_and_redirect_fail",
			apiStatus:      http.StatusForbidden,
			redirectStatus: http.StatusInternalServerError,
			wantErr:        true,
			wantOut:        "could not resolve the latest release; set LAMBE_VERSION",
		},
		{
			name:           "explicit_lambe_version_skips_resolution",
			apiStatus:      http.StatusForbidden,
			redirectStatus: http.StatusInternalServerError,
			env:            map[string]string{"LAMBE_VERSION": "0.15.1"},
			wantOut:        "lambe v0.15.1",
			checkReq: func(t *testing.T, apiHits, latestHits int, _ string) {
				t.Helper()
				if apiHits != 0 || latestHits != 0 {
					t.Errorf("apiHits=%d latestHits=%d, want 0 and 0", apiHits, latestHits)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var apiHits, latestHits int
			var authHeader string

			mux := http.NewServeMux()
			mux.HandleFunc("/api/releases/latest", func(w http.ResponseWriter, r *http.Request) {
				apiHits++
				authHeader = r.Header.Get("Authorization")
				w.WriteHeader(tc.apiStatus)
				_, _ = w.Write([]byte(tc.apiBody))
			})
			mux.HandleFunc("/releases/latest", func(w http.ResponseWriter, r *http.Request) {
				latestHits++
				if tc.redirectStatus == http.StatusFound {
					http.Redirect(w, r, "/releases/tag/v0.15.1", http.StatusFound)
					return
				}
				w.WriteHeader(tc.redirectStatus)
			})
			mux.HandleFunc("/releases/tag/v0.15.1", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			})
			mux.HandleFunc("/releases/download/v0.15.1/"+archiveName, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write(archiveBytes)
			})
			mux.HandleFunc("/releases/download/v0.15.1/checksums.txt", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(checksums))
			})

			srv := httptest.NewServer(mux)
			defer srv.Close()

			home := t.TempDir()
			installDir := filepath.Join(home, ".local", "bin")
			cmd := exec.Command("sh", scriptPath) // #nosec G204 -- fixed repo script under test.
			env := append(os.Environ(),
				"HOME="+home,
				"LAMBE_INSTALL_DIR="+installDir,
				"LAMBE_API_URL="+srv.URL+"/api/releases/latest",
				"LAMBE_RELEASES_URL="+srv.URL+"/releases",
				"LAMBE_PRIVATE_RELEASE=0",
				"LAMBE_VERSION=",
				"GITHUB_TOKEN=",
			)
			for k, v := range tc.env {
				env = append(env, k+"="+v)
			}
			cmd.Env = env

			out, err := cmd.CombinedOutput()
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got success:\n%s", out)
				}
				if !strings.Contains(string(out), tc.wantOut) {
					t.Fatalf("output %q does not contain %q", string(out), tc.wantOut)
				}
				return
			}
			if err != nil {
				t.Fatalf("install.sh failed: %v\n%s", err, out)
			}
			if !strings.Contains(string(out), tc.wantOut) {
				t.Errorf("output %q does not contain %q", string(out), tc.wantOut)
			}
			installed := filepath.Join(installDir, "lambe")
			if _, statErr := os.Stat(installed); statErr != nil {
				t.Fatalf("installed binary missing: %v", statErr)
			}
			if tc.checkReq != nil {
				tc.checkReq(t, apiHits, latestHits, authHeader)
			}
		})
	}
}

func buildTestTarGz(t *testing.T, name, body string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	hdr := &tar.Header{
		Name: name,
		Mode: 0o755,
		Size: int64(len(body)),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(body)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
