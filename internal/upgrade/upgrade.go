// Package upgrade installs a released binary over the running one.
//
// Deploying by hand means "clone the branch on the box, build it, install it by
// rename, remember to restart the web unit" — and the one time the build was cut
// short, the installed binary segfaulted on `version`. This is the same operation
// with the parts that go wrong removed: the artifact comes from a release, its
// checksum is verified, the old binary is kept, and the swap is a rename.
package upgrade

import (
	"context"
	"crypto/sha256"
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
)

// Defaults for a real deployment.
const (
	DefaultRepo   = "satheeshds/issuewright"
	DefaultPrefix = "/usr/local/bin"
	BinaryName    = "issuewright"
)

// Options configure one upgrade.
type Options struct {
	// Repo is the GitHub repository releases come from.
	Repo string
	// Version is a tag (v0.3.0) or empty for the newest release.
	Version string
	// Prefix is the directory the installed binary lives in.
	Prefix string
	// GOOS/GOARCH default to the running platform; injectable for tests.
	GOOS, GOARCH string
	// BaseURL is where assets are downloaded from, APIURL where the newest release
	// is looked up. Both are injectable so the tests never touch the network.
	BaseURL string
	APIURL  string
	// Token, when set, authenticates the API call (GH_TOKEN). Downloads from a public
	// release need no token.
	Token  string
	Client *http.Client
	Log    io.Writer
	DryRun bool
}

// Result is what happened.
type Result struct {
	Repo    string
	Version string
	Path    string
	Backup  string
	Bytes   int64
	// DryRun is true when nothing was written.
	DryRun bool
}

func (o *Options) fill() {
	if o.Repo == "" {
		o.Repo = DefaultRepo
	}
	if o.Prefix == "" {
		o.Prefix = DefaultPrefix
	}
	if o.GOOS == "" {
		o.GOOS = runtime.GOOS
	}
	if o.GOARCH == "" {
		o.GOARCH = runtime.GOARCH
	}
	if o.BaseURL == "" {
		o.BaseURL = "https://github.com/" + o.Repo + "/releases/download"
	}
	if o.APIURL == "" {
		o.APIURL = "https://api.github.com"
	}
	if o.Client == nil {
		o.Client = &http.Client{Timeout: 5 * time.Minute}
	}
	if o.Log == nil {
		o.Log = io.Discard
	}
}

// AssetName is the release asset for this platform. The name is a contract with
// deploy/provision.sh and with the release workflow.
func AssetName(goos, goarch string) (string, error) {
	if goos != "linux" {
		return "", fmt.Errorf("upgrade: no released build for %s/%s (only linux)", goos, goarch)
	}
	switch goarch {
	case "amd64", "arm64":
		return "issuewright-linux-" + goarch, nil
	}
	return "", fmt.Errorf("upgrade: no released build for %s/%s (only amd64 and arm64)", goos, goarch)
}

// Run installs the requested version, verifying its checksum, and keeps the previous
// binary beside it.
func Run(ctx context.Context, opt Options) (Result, error) {
	opt.fill()
	asset, err := AssetName(opt.GOOS, opt.GOARCH)
	if err != nil {
		return Result{}, err
	}
	version := opt.Version
	if version == "" || version == "latest" {
		version, err = latestVersion(ctx, opt)
		if err != nil {
			return Result{}, err
		}
	}
	res := Result{Repo: opt.Repo, Version: version, Path: filepath.Join(opt.Prefix, BinaryName), DryRun: opt.DryRun}

	binary, err := opt.get(ctx, opt.BaseURL+"/"+version+"/"+asset)
	if err != nil {
		return res, fmt.Errorf("download %s: %w", asset, err)
	}
	sums, err := opt.get(ctx, opt.BaseURL+"/"+version+"/SHA256SUMS")
	if err != nil {
		return res, fmt.Errorf("download SHA256SUMS: %w (refusing to install an unverified binary)", err)
	}
	want := sumFor(string(sums), asset)
	if want == "" {
		return res, fmt.Errorf("SHA256SUMS for %s has no entry for %s", version, asset)
	}
	got := fmt.Sprintf("%x", sha256.Sum256(binary))
	if got != want {
		return res, fmt.Errorf("checksum mismatch for %s: got %s, want %s", asset, got, want)
	}
	res.Bytes = int64(len(binary))
	fmt.Fprintf(opt.Log, "upgrade: %s %s, sha256 ok (%d bytes)\n", version, asset, res.Bytes)

	if opt.DryRun {
		fmt.Fprintf(opt.Log, "upgrade: would install to %s (dry run)\n", res.Path)
		return res, nil
	}

	if err := install(res.Path, binary, &res.Backup); err != nil {
		return res, err
	}
	fmt.Fprintf(opt.Log, "upgrade: installed %s at %s (previous binary kept as %s)\n",
		version, res.Path, res.Backup)
	return res, nil
}

func (o Options) get(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if o.Token != "" {
		req.Header.Set("Authorization", "Bearer "+o.Token)
	}
	resp, err := o.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", url, strings.TrimSpace(resp.Status))
	}
	// A release asset is tens of megabytes; anything wildly larger is not one.
	return io.ReadAll(io.LimitReader(resp.Body, 200<<20))
}

// latestVersion reads the newest published tag, so "latest" is a real version and
// not whatever this binary happens to be.
func latestVersion(ctx context.Context, opt Options) (string, error) {
	url := strings.TrimSuffix(opt.APIURL, "/") + "/repos/" + opt.Repo + "/releases/latest"
	raw, err := opt.get(ctx, url)
	if err != nil {
		return "", fmt.Errorf("look up the newest release: %w", err)
	}
	var rel struct {
		TagName string `json:"tag_name"`
	}
	if err := json.Unmarshal(raw, &rel); err != nil {
		return "", fmt.Errorf("parse the release: %w", err)
	}
	if rel.TagName == "" {
		return "", errors.New("the newest release has no tag")
	}
	return rel.TagName, nil
}

// sumFor picks an asset's checksum out of a `sha256sum` file.
func sumFor(sums, asset string) string {
	for _, line := range strings.Split(sums, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		name := strings.TrimPrefix(fields[len(fields)-1], "*")
		if name == asset {
			return fields[0]
		}
	}
	return ""
}

// install writes the binary beside the target and renames it into place, keeping the
// old one as issuewright.prev.
//
// Rename, never write over: a tick or the web service may be executing that file, and
// overwriting a running binary fails with "text file busy" or, worse, leaves a
// truncated file that segfaults at startup. A rename swaps the inode; the running
// process keeps the old one.
func install(path string, binary []byte, backup *string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("install: %w", err)
	}
	tmp := filepath.Join(dir, BinaryName+".new")
	if err := os.WriteFile(tmp, binary, 0o755); err != nil {
		return fmt.Errorf("install: write %s: %w", tmp, err)
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("install: chmod %s: %w", tmp, err)
	}
	// Keep the previous binary before the swap, so a failure leaves a working install.
	prev := filepath.Join(dir, BinaryName+".prev")
	if _, err := os.Stat(path); err == nil {
		_ = os.Remove(prev)
		if err := os.Rename(path, prev); err != nil {
			os.Remove(tmp)
			return fmt.Errorf("install: keep the previous binary: %w", err)
		}
		*backup = prev
	}
	if err := os.Rename(tmp, path); err != nil {
		// Put the old one back: a half-installed binary is worse than an old one.
		if *backup != "" {
			_ = os.Rename(*backup, path)
			*backup = ""
		}
		os.Remove(tmp)
		return fmt.Errorf("install: %w", err)
	}
	return nil
}
