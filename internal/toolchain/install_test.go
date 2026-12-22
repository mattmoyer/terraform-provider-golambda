package toolchain

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"golang.org/x/mod/sumdb/dirhash"
)

// zipFile is one entry of a module zip. A trailing slash makes a directory.
type zipFile struct{ name, body string }

// serveZip serves files as every toolchain and returns a Fetcher that trusts
// their hash.
func serveZip(t *testing.T, files ...zipFile) *Fetcher {
	t.Helper()
	p := filepath.Join(t.TempDir(), "tc.zip")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for _, zf := range files {
		w, err := zw.Create(zf.name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(zf.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(zw.Close(), f.Close()); err != nil {
		t.Fatal(err)
	}
	h, err := dirhash.HashZip(p, dirhash.Hash1)
	if err != nil {
		t.Fatal(err)
	}
	srv := fakeProxy(t, p, nil)
	return newFetcher(t.TempDir(), srv.URL, fakeVerifier{ModuleVersion(testVersion, "linux", "amd64"): h})
}

type verifierFunc func(path, version string) ([]string, error)

func (f verifierFunc) Lookup(path, version string) ([]string, error) { return f(path, version) }

const testPrefix = ModulePath + "@v0.0.1-go" + testVersion + ".linux-amd64/"

func TestEnsureDefaultsToHostPlatform(t *testing.T) {
	mv := ModuleVersion(testVersion, runtime.GOOS, runtime.GOARCH)
	zp, h := fakeToolchainZip(t, mv)
	srv := fakeProxy(t, zp, nil)
	cache := t.TempDir()
	// A trailing slash on the proxy URL is harmless, as it is for GOPROXY.
	f := &Fetcher{CacheDir: cache, Proxy: srv.URL + "/", Verifier: fakeVerifier{mv: h}, HTTPClient: srv.Client()}
	root, err := f.Ensure(context.Background(), testVersion)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(cache, "toolchains", mv); root != want {
		t.Errorf("root = %s, want %s", root, want)
	}
	if st, err := os.Stat(GoBinary(root)); err != nil || !st.Mode().IsRegular() {
		t.Errorf("GoBinary(%s) isn't the installed go command: %v", root, err)
	}
}

// Parallel resources share a Fetcher and must share one large download.
func TestEnsureDownloadsOncePerFetcher(t *testing.T) {
	mv := ModuleVersion(testVersion, "linux", "amd64")
	zp, h := fakeToolchainZip(t, mv)
	var hits atomic.Int32
	srv := fakeProxy(t, zp, &hits)
	f := newFetcher(t.TempDir(), srv.URL, fakeVerifier{mv: h})
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, err := f.Ensure(context.Background(), testVersion); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if hits.Load() != 1 {
		t.Errorf("downloads = %d, want 1", hits.Load())
	}
}

func TestEnsureDownloadErrors(t *testing.T) {
	for name, c := range map[string]struct {
		handler http.HandlerFunc
		want    string
	}{
		"not found": {http.NotFound, "is the Go version correct?"},
		"gone":      {func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusGone) }, "is the Go version correct?"},
		"server error": {func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
		}, "502 Bad Gateway"},
		"truncated": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "1000")
			w.Write([]byte("short"))
		}, "downloading"},
		"not a zip": {func(w http.ResponseWriter, _ *http.Request) {
			w.Write([]byte("<html>captive portal</html>"))
		}, "hashing toolchain zip"},
	} {
		srv := httptest.NewServer(c.handler)
		cache := t.TempDir()
		_, err := newFetcher(cache, srv.URL, fakeVerifier{}).Ensure(context.Background(), testVersion)
		srv.Close()
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want containing %q", name, err, c.want)
		}
		if err != nil && !strings.Contains(err.Error(), "installing Go "+testVersion+" for linux/amd64") {
			t.Errorf("%s: err = %v, want the version and platform", name, err)
		}
		assertNothingInstalled(t, name, cache)
	}
}

func TestEnsureStopsWhenCanceled(t *testing.T) {
	f := serveZip(t, zipFile{testPrefix + "bin/go", "x"})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := f.Ensure(ctx, testVersion); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}

// Nothing may be installed unless the checksum database vouches for it.
func TestEnsureRequiresVerification(t *testing.T) {
	offline := errors.New("database offline")
	for name, c := range map[string]struct {
		verifier Verifier
		want     string
	}{
		"no verifier":   {nil, "no checksum verifier"},
		"lookup failed": {verifierFunc(func(string, string) ([]string, error) { return nil, offline }), "database offline"},
		"no entry":      {verifierFunc(func(string, string) ([]string, error) { return nil, nil }), "no entry"},
		"other version": {verifierFunc(func(path, version string) ([]string, error) {
			return []string{path + " v0.0.1-go1.2.3.linux-amd64 h1:x="}, nil
		}), "no entry"},
	} {
		f := serveZip(t, zipFile{testPrefix + "bin/go", "x"})
		f.Verifier = c.verifier
		if _, err := f.Ensure(context.Background(), testVersion); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want containing %q", name, err, c.want)
		}
		assertNothingInstalled(t, name, f.CacheDir)
	}
}

func TestEnsureRejectsBadArchives(t *testing.T) {
	goBin := zipFile{testPrefix + "bin/go", "x"}
	for name, c := range map[string]struct {
		files []zipFile
		want  string
	}{
		"path traversal": {[]zipFile{goBin, {testPrefix + "../../../evil", "x"}}, "unsafe path"},
		"foreign prefix": {[]zipFile{goBin, {"example.com/other@v1.0.0/file", "x"}}, "unexpected file"},
		"duplicate file": {[]zipFile{goBin, goBin}, "exist"},
		"no go command":  {[]zipFile{{testPrefix + "VERSION", "x"}}, "no bin/go"},
		"file as dir":    {[]zipFile{goBin, {testPrefix + "bin/go/x", "x"}}, "not a directory"},
	} {
		f := serveZip(t, c.files...)
		if _, err := f.Ensure(context.Background(), testVersion); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want containing %q", name, err, c.want)
		}
		assertNothingInstalled(t, name, f.CacheDir)
	}
}

// A file that can't be read back in full must not be installed as if it were
// complete.
func TestExtractReportsCorruptFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "tc.zip")
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.CreateHeader(&zip.FileHeader{Name: testPrefix + "bin/go", Method: zip.Store})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("original contents")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	data := bytes.Replace(buf.Bytes(), []byte("original"), []byte("tampered"), 1)
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := extract(p, testPrefix, t.TempDir()); !errors.Is(err, zip.ErrChecksum) {
		t.Errorf("err = %v, want %v", err, zip.ErrChecksum)
	}
}

func TestEnsureIgnoresDirectoryEntries(t *testing.T) {
	f := serveZip(t, zipFile{testPrefix, ""}, zipFile{testPrefix + "bin/", ""}, zipFile{testPrefix + "bin/go", "x"})
	root, err := f.Ensure(context.Background(), testVersion)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(root, "bin", "go")); err != nil || string(b) != "x" {
		t.Errorf("bin/go = %q, %v", b, err)
	}
}

// Another process can finish installing between our check and our rename.
func TestEnsureLosesInstallRace(t *testing.T) {
	for name, c := range map[string]struct {
		winner string // file the other process leaves behind
		ok     bool
	}{
		"complete":   {"bin/go", true},
		"incomplete": {"VERSION", false},
	} {
		f := serveZip(t, zipFile{testPrefix + "bin/go", "ours"})
		trusted := f.Verifier
		root := filepath.Join(f.CacheDir, "toolchains", ModuleVersion(testVersion, "linux", "amd64"))
		f.Verifier = verifierFunc(func(path, version string) ([]string, error) {
			p := filepath.Join(root, c.winner)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Error(err)
			}
			if err := os.WriteFile(p, []byte("theirs"), 0o755); err != nil {
				t.Error(err)
			}
			return trusted.Lookup(path, version)
		})
		got, err := f.Ensure(context.Background(), testVersion)
		if c.ok && (err != nil || got != root) {
			t.Errorf("%s: Ensure = %q, %v; want the other process's copy", name, got, err)
		}
		if !c.ok && err == nil {
			t.Errorf("%s: Ensure returned a toolchain without a go command", name)
		}
	}
}

func TestInstalledNeedsRegularFile(t *testing.T) {
	root := t.TempDir()
	if installed(root) {
		t.Error("an empty directory counts as installed")
	}
	if err := os.MkdirAll(GoBinary(root), 0o755); err != nil {
		t.Fatal(err)
	}
	if installed(root) {
		t.Error("a directory named go counts as installed")
	}
}

func TestValidVersion(t *testing.T) {
	for v, want := range map[string]bool{
		"1.27.4": true, "1.28rc1": true, "1.21.0": true,
		"go1.27.4": false, "1": false, "2.0.0": false, "1.27.4 ": false, "1.27.4/..": false, "latest": false, "": false,
	} {
		if got := ValidVersion(v); got != want {
			t.Errorf("ValidVersion(%q) = %v", v, got)
		}
	}
}

func assertNothingInstalled(t *testing.T, name, cache string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(cache, "toolchains"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("%s: left %v in the toolchains directory", name, entries)
	}
}
