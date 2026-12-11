package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// releasesURL is where releases are published; a variable so tests can use a fake server.
var releasesURL = "https://github.com/sara-nl/sram-s3-cli/releases"

// executable finds the running binary; a variable so tests can point it at a scratch file.
var executable = os.Executable

// maxBinarySize bounds the download.
const maxBinarySize = 100 << 20

func runUpdate(args []string) int {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var check bool
	fs.BoolVar(&check, "check", false, "only check for a newer release")
	if err := fs.Parse(args); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "unexpected argument %q\n", fs.Arg(0))
		return 2
	}

	current, ok := parseVersion(version)
	if !ok {
		return fail(fmt.Errorf("this is not a release build (version %q); install a release with install.sh", version))
	}
	client := &http.Client{Timeout: 2 * time.Minute}
	tag, err := latestReleaseTag(client)
	if err != nil {
		return fail(err)
	}
	available, hasV := strings.CutPrefix(tag, "v")
	latest, ok := parseVersion(available)
	if !hasV || !ok {
		return fail(fmt.Errorf("latest release has an unexpected tag %q", tag))
	}
	installed := version

	switch c := compareVersions(current, latest); {
	case c == 0:
		fmt.Fprintf(os.Stderr, "sram-s3 %s is the latest release.\n", installed)
		return 0
	case c > 0:
		fmt.Fprintf(os.Stderr, "sram-s3 %s is newer than the latest release (%s).\n", installed, available)
		return 0
	}
	if check {
		fmt.Fprintf(os.Stderr, "sram-s3 %s is available (installed: %s). Run: sram-s3 update\n", available, installed)
		return 0
	}

	exe, err := executable()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	if err != nil {
		return fail(fmt.Errorf("cannot find the sram-s3 binary: %w", err))
	}
	fmt.Fprintf(os.Stderr, "Updating sram-s3 %s to %s …\n", installed, available)
	binary, err := downloadRelease(client, tag)
	if err != nil {
		return fail(err)
	}
	if err := replaceExecutable(exe, binary, available); err != nil {
		return fail(err)
	}
	fmt.Fprintf(os.Stderr, "Updated %s to sram-s3 %s.\n", exe, available)
	return 0
}

// latestReleaseTag reads the tag of the latest release from GitHub's redirect
// (…/releases/latest → …/releases/tag/<tag>), without the API and its rate limit.
func latestReleaseTag(client *http.Client) (string, error) {
	noRedirect := *client
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := httpGet(&noRedirect, releasesURL+"/latest")
	if err != nil {
		return "", fmt.Errorf("cannot look up the latest release: %w", err)
	}
	resp.Body.Close()
	loc := resp.Header.Get("Location")
	if resp.StatusCode < 300 || resp.StatusCode >= 400 || !strings.Contains(loc, "/releases/tag/") {
		return "", fmt.Errorf("cannot look up the latest release: %s gave HTTP %d", releasesURL+"/latest", resp.StatusCode)
	}
	return path.Base(loc), nil
}

// downloadRelease downloads this platform's binary of release tag and checks it against the
// release's checksums.sha256.
func downloadRelease(client *http.Client, tag string) ([]byte, error) {
	name := fmt.Sprintf("sram-s3-%s-%s", runtime.GOOS, runtime.GOARCH)
	base := releasesURL + "/download/" + tag + "/"
	sums, err := download(client, base+"checksums.sha256", 1<<20)
	if err != nil {
		return nil, err
	}
	want := checksumFor(sums, name)
	if want == "" {
		return nil, fmt.Errorf("release %s has no binary %s", tag, name)
	}
	binary, err := download(client, base+name, maxBinarySize)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(binary)
	if got := hex.EncodeToString(sum[:]); got != want {
		return nil, fmt.Errorf("checksum mismatch for %s (expected %s, got %s); nothing installed", name, want, got)
	}
	return binary, nil
}

// checksumFor returns the hex SHA-256 of name in a sha256sum-style file, or "".
func checksumFor(sums []byte, name string) string {
	sc := bufio.NewScanner(bytes.NewReader(sums))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) == 2 && strings.TrimPrefix(fields[1], "*") == name {
			return strings.ToLower(fields[0])
		}
	}
	return ""
}

func download(client *http.Client, url string, limit int64) ([]byte, error) {
	resp, err := httpGet(client, url)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download %s: HTTP %d", url, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", url, err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("download %s: larger than %d bytes", url, limit)
	}
	return data, nil
}

func httpGet(client *http.Client, url string) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "sram-s3/"+version)
	return client.Do(req)
}

// replaceExecutable writes binary next to exe, checks that it runs and reports wantVersion,
// and renames it over exe. On any error exe is left as it was.
func replaceExecutable(exe string, binary []byte, wantVersion string) (err error) {
	dir := filepath.Dir(exe)
	tmp, err := os.CreateTemp(dir, ".sram-s3-update-*")
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			return fmt.Errorf("cannot write to %s; run: sudo %s update", dir, exe)
		}
		return err
	}
	defer func() {
		if err != nil {
			os.Remove(tmp.Name())
		}
	}()
	if _, err = tmp.Write(binary); err != nil {
		tmp.Close()
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	if err = os.Chmod(tmp.Name(), 0o755); err != nil {
		return err
	}
	out, runErr := exec.Command(tmp.Name(), "version").Output()
	if got := strings.TrimSpace(string(out)); runErr != nil || got != "sram-s3 "+wantVersion {
		return fmt.Errorf("the downloaded binary does not run as expected (%q, %v); nothing installed", got, runErr)
	}
	return os.Rename(tmp.Name(), exe)
}

// parseVersion accepts X.Y.Z, as a release prints it (its tag is vX.Y.Z), and nothing else.
func parseVersion(s string) ([3]int, bool) {
	var v [3]int
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return v, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || p == "" || p[0] == '+' {
			return v, false
		}
		v[i] = n
	}
	return v, true
}

func compareVersions(a, b [3]int) int {
	for i := range a {
		if a[i] != b[i] {
			if a[i] < b[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}
