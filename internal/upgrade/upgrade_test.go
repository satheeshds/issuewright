package upgrade

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// release serves one version's assets: the binary and its sums.
func release(t *testing.T, version string, binary []byte) *httptest.Server {
	t.Helper()
	sum := fmt.Sprintf("%x", sha256.Sum256(binary))
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/SHA256SUMS"):
			fmt.Fprintf(w, "%s  issuewright-linux-amd64\n", sum)
		case strings.HasSuffix(r.URL.Path, "/issuewright-linux-amd64"):
			w.Write(binary)
		case strings.Contains(r.URL.Path, "/releases/latest"):
			fmt.Fprintf(w, `{"tag_name":%q}`, version)
		default:
			http.NotFound(w, r)
		}
	}))
}

func opts(t *testing.T, srv *httptest.Server) Options {
	t.Helper()
	return Options{
		Repo: "acme/iw", Prefix: t.TempDir(), GOOS: "linux", GOARCH: "amd64",
		BaseURL: srv.URL, APIURL: srv.URL, Log: &bytes.Buffer{},
	}
}

func TestUpgradeInstallsAndKeepsTheOldBinary(t *testing.T) {
	srv := release(t, "v0.3.0", []byte("new binary"))
	defer srv.Close()

	o := opts(t, srv)
	target := filepath.Join(o.Prefix, BinaryName)
	if err := os.WriteFile(target, []byte("old binary"), 0o755); err != nil {
		t.Fatal(err)
	}

	res, err := Run(context.Background(), o)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Version != "v0.3.0" || res.Bytes != int64(len("new binary")) {
		t.Errorf("result = %+v", res)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "new binary" {
		t.Errorf("installed %q, want the released binary", got)
	}
	info, err := os.Stat(target)
	if err != nil || info.Mode().Perm()&0o111 == 0 {
		t.Errorf("the installed binary must be executable: %v %v", info, err)
	}
	prev, err := os.ReadFile(filepath.Join(o.Prefix, BinaryName+".prev"))
	if err != nil || string(prev) != "old binary" {
		t.Errorf("the previous binary was not kept: %q %v", prev, err)
	}
	if _, err := os.Stat(filepath.Join(o.Prefix, BinaryName+".new")); !os.IsNotExist(err) {
		t.Error("the temporary file was left behind")
	}
}

func TestUpgradeRefusesABadChecksum(t *testing.T) {
	binary := []byte("new binary")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/SHA256SUMS"):
			fmt.Fprint(w, strings.Repeat("0", 64)+"  issuewright-linux-amd64\n")
		default:
			w.Write(binary)
		}
	}))
	defer srv.Close()

	o := opts(t, srv)
	o.Version = "v0.3.0"
	target := filepath.Join(o.Prefix, BinaryName)
	if err := os.WriteFile(target, []byte("old binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(context.Background(), o); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("a bad checksum must be refused, got %v", err)
	}
	if got, _ := os.ReadFile(target); string(got) != "old binary" {
		t.Errorf("the target was modified despite a bad checksum: %q", got)
	}
}

func TestUpgradeRefusesToInstallWithoutSums(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "SHA256SUMS") {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte("new binary"))
	}))
	defer srv.Close()

	o := opts(t, srv)
	o.Version = "v0.3.0"
	if _, err := Run(context.Background(), o); err == nil || !strings.Contains(err.Error(), "SHA256SUMS") {
		t.Fatalf("missing sums must be refused, got %v", err)
	}
}

func TestUpgradeResolvesLatest(t *testing.T) {
	srv := release(t, "v0.4.1", []byte("newest"))
	defer srv.Close()
	res, err := Run(context.Background(), opts(t, srv))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Version != "v0.4.1" {
		t.Errorf("version = %q, want the newest tag", res.Version)
	}
}

func TestUpgradeDryRunWritesNothing(t *testing.T) {
	srv := release(t, "v0.3.0", []byte("new binary"))
	defer srv.Close()
	o := opts(t, srv)
	o.DryRun = true
	res, err := Run(context.Background(), o)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !res.DryRun {
		t.Error("result should say it was a dry run")
	}
	if _, err := os.Stat(filepath.Join(o.Prefix, BinaryName)); !os.IsNotExist(err) {
		t.Error("a dry run installed the binary")
	}
}

func TestAssetName(t *testing.T) {
	if got, err := AssetName("linux", "arm64"); err != nil || got != "issuewright-linux-arm64" {
		t.Errorf("AssetName = %q, %v", got, err)
	}
	for _, c := range []struct{ goos, goarch string }{{"darwin", "arm64"}, {"linux", "386"}, {"windows", "amd64"}} {
		if _, err := AssetName(c.goos, c.goarch); err == nil {
			t.Errorf("%s/%s should have no released build", c.goos, c.goarch)
		}
	}
}

func TestSumFor(t *testing.T) {
	sums := strings.Repeat("a", 64) + "  other\n" + strings.Repeat("b", 64) + "  *issuewright-linux-arm64\n"
	if got := sumFor(sums, "issuewright-linux-arm64"); got != strings.Repeat("b", 64) {
		t.Errorf("sumFor = %q, want the star-prefixed entry", got)
	}
	if got := sumFor(sums, "missing"); got != "" {
		t.Errorf("sumFor(missing) = %q", got)
	}
}
