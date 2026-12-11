package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const oldBinary = "#!/bin/sh\necho 'sram-s3 2.0.0'\n"

// fakeBinary is a shell script that answers `version` like a release binary.
func fakeBinary(v string) []byte {
	return []byte(fmt.Sprintf("#!/bin/sh\necho 'sram-s3 %s'\n", v))
}

type fakeRelease struct {
	tag      string // latest release tag; "" → no redirect
	binary   []byte
	checksum string // overrides the real checksum when set; "-" leaves the line out
}

// serveReleases starts a fake GitHub releases site and points releasesURL at it.
func serveReleases(t *testing.T, rel fakeRelease) {
	t.Helper()
	name := fmt.Sprintf("sram-s3-%s-%s", runtime.GOOS, runtime.GOARCH)
	sum := sha256.Sum256(rel.binary)
	checksum := hex.EncodeToString(sum[:])
	if rel.checksum != "" {
		checksum = rel.checksum
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		if rel.tag == "" {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Redirect(w, r, "/releases/tag/"+rel.tag, http.StatusFound)
	})
	mux.HandleFunc("/releases/download/"+rel.tag+"/checksums.sha256", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s  sram-s3-other-arch\n", strings.Repeat("0", 64))
		if checksum != "-" {
			fmt.Fprintf(w, "%s  %s\n", checksum, name)
		}
	})
	mux.HandleFunc("/releases/download/"+rel.tag+"/"+name, func(w http.ResponseWriter, r *http.Request) {
		w.Write(rel.binary)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	old := releasesURL
	releasesURL = srv.URL + "/releases"
	t.Cleanup(func() { releasesURL = old })
}

// installed puts a fake "installed" binary in a temp dir and points executable at it.
func installed(t *testing.T, v string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell-script binaries")
	}
	exe := filepath.Join(t.TempDir(), "sram-s3")
	if err := os.WriteFile(exe, []byte(oldBinary), 0o755); err != nil {
		t.Fatal(err)
	}
	oldExe, oldVersion := executable, version
	executable = func() (string, error) { return exe, nil }
	version = v
	t.Cleanup(func() { executable, version = oldExe, oldVersion })
	return exe
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestUpdateReplacesBinary(t *testing.T) {
	exe := installed(t, "2.0.0")
	serveReleases(t, fakeRelease{tag: "v2.1.0", binary: fakeBinary("2.1.0")})
	if code := runUpdate(nil); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if got := readFile(t, exe); got != string(fakeBinary("2.1.0")) {
		t.Fatalf("binary not replaced: %q", got)
	}
	if entries, _ := os.ReadDir(filepath.Dir(exe)); len(entries) != 1 {
		t.Fatalf("temporary file left behind: %v", entries)
	}
}

func TestUpdateUpToDateOrCheckLeavesBinary(t *testing.T) {
	cases := []struct {
		name, version, tag string
		args               []string
	}{
		{"same version", "2.0.0", "v2.0.0", nil},
		{"newer installed", "2.1.0", "v2.0.0", nil},
		{"check only", "2.0.0", "v2.1.0", []string{"--check"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exe := installed(t, tc.version)
			serveReleases(t, fakeRelease{tag: tc.tag, binary: fakeBinary("x")})
			if code := runUpdate(tc.args); code != 0 {
				t.Fatalf("exit %d", code)
			}
			if got := readFile(t, exe); got != oldBinary {
				t.Fatalf("binary changed: %q", got)
			}
		})
	}
}

func TestUpdateRefusals(t *testing.T) {
	cases := []struct {
		name    string
		version string
		rel     fakeRelease
	}{
		{"dev build", "dev", fakeRelease{tag: "v2.1.0", binary: fakeBinary("2.1.0")}},
		{"git describe build", "v2.0.0-3-gabc1234-dirty", fakeRelease{tag: "v2.1.0", binary: fakeBinary("2.1.0")}},
		{"make build on a tag", "v2.0.0", fakeRelease{tag: "v2.1.0", binary: fakeBinary("2.1.0")}},
		{"tag without v", "2.0.0", fakeRelease{tag: "2.1.0", binary: fakeBinary("2.1.0")}},
		{"no redirect", "2.0.0", fakeRelease{tag: "", binary: fakeBinary("2.1.0")}},
		{"bad tag", "2.0.0", fakeRelease{tag: "nightly", binary: fakeBinary("2.1.0")}},
		{"checksum mismatch", "2.0.0", fakeRelease{tag: "v2.1.0", binary: fakeBinary("2.1.0"), checksum: strings.Repeat("a", 64)}},
		{"no checksum line", "2.0.0", fakeRelease{tag: "v2.1.0", binary: fakeBinary("2.1.0"), checksum: "-"}},
		{"wrong version inside", "2.0.0", fakeRelease{tag: "v2.1.0", binary: fakeBinary("2.0.9")}},
		{"does not run", "2.0.0", fakeRelease{tag: "v2.1.0", binary: []byte("\x7fELFgarbage")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exe := installed(t, tc.version)
			serveReleases(t, tc.rel)
			if code := runUpdate(nil); code != 1 {
				t.Fatalf("exit %d, want 1", code)
			}
			if got := readFile(t, exe); got != oldBinary {
				t.Fatalf("binary changed: %q", got)
			}
			if entries, _ := os.ReadDir(filepath.Dir(exe)); len(entries) != 1 {
				t.Fatalf("temporary file left behind: %v", entries)
			}
		})
	}
}

func TestReplaceExecutableReadOnlyDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write anywhere")
	}
	exe := installed(t, "2.0.0")
	dir := filepath.Dir(exe)
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	err := replaceExecutable(exe, fakeBinary("2.1.0"), "2.1.0")
	if err == nil || !strings.Contains(err.Error(), "sudo "+exe+" update") {
		t.Fatalf("want sudo hint, got %v", err)
	}
}

func TestParseVersion(t *testing.T) {
	ok := map[string][3]int{"2.0.0": {2, 0, 0}, "1.10.3": {1, 10, 3}}
	for s, want := range ok {
		if got, good := parseVersion(s); !good || got != want {
			t.Errorf("parseVersion(%q) = %v, %v", s, got, good)
		}
	}
	for _, s := range []string{"", "dev", "v2.0.0", " 2.0.0", "2.0", "2.0.0.1", "v2.0.0-rc1", "v2.0.0-3-gabc", "2.+1.0", "2.-1.0", "a.b.c"} {
		if _, good := parseVersion(s); good {
			t.Errorf("parseVersion(%q) accepted", s)
		}
	}
	if compareVersions([3]int{1, 10, 0}, [3]int{1, 9, 9}) != 1 || compareVersions([3]int{1, 2, 3}, [3]int{1, 2, 3}) != 0 ||
		compareVersions([3]int{0, 9, 0}, [3]int{1, 0, 0}) != -1 {
		t.Error("compareVersions")
	}
}
