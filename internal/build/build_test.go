package build

import (
	"bytes"
	"context"
	"debug/buildinfo"
	"debug/elf"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestParseTarget(t *testing.T) {
	good := []string{
		"github.com/org/repo/cmd/handler@0123abc",
		"github.com/org/repo@0123456789abcdef0123456789abcdef01234567",
		"github.com/org/repo@" + strings.Repeat("a", 7),
		"github.com/org/repo/v2/cmd/x@v2.3.4",
		"github.com/org/repo@v0.0.0-20250915201037-7f05d217867b",
		"github.com/org/repo@v1.2.3-rc.1",
	}
	for _, s := range good {
		pkg, version, err := ParseTarget(s)
		if err != nil {
			t.Errorf("ParseTarget(%q): %v", s, err)
		}
		if pkg+"@"+version != s || strings.Contains(version, "@") {
			t.Errorf("ParseTarget(%q) = %q, %q", s, pkg, version)
		}
	}
	bad := []string{
		"github.com/org/repo",
		"github.com/org/repo@latest",
		"github.com/org/repo@main",
		"github.com/org/repo@v1.2",
		"github.com/org/repo@v1.2.3+meta",
		"github.com/org/repo@ABCDEF1",
		"github.com/org/repo@" + strings.Repeat("a", 6),
		"github.com/org/repo@" + strings.Repeat("a", 41),
		"../relative@v1.0.0",
		"@v1.0.0",
	}
	for _, s := range bad {
		if _, _, err := ParseTarget(s); err == nil {
			t.Errorf("ParseTarget(%q) succeeded", s)
		}
	}
}

// binaryNameCases are main packages in directory dir of module mod. The names
// come from `go list -f '{{.Target}}'`; TestBinaryNameMatchesGo checks them.
var binaryNameCases = []struct{ mod, dir, want string }{
	{"github.com/org/repo", "cmd/handler", "handler"},
	{"github.com/org/repo", ".", "repo"},
	{"github.com/org/repo/v2", ".", "repo"},
	{"github.com/org/repo/v2", "cmd/x", "x"},
	// A version directory is skipped wherever the package is in the module.
	{"github.com/org/repo", "v2", "repo"},
	{"github.com/org/repo", "cmd/tool/v2", "tool"},
	{"github.com/org/repo", "cmd/tool/v10", "tool"},
	{"github.com/org/repo/v2", "cmd/tool/v3", "tool"},
	{"github.com/org/repo", "cmd/v2/v3", "v2"}, // only one element is skipped
	// These aren't major version suffixes.
	{"github.com/org/repo", "cmd/tool/v", "v"},
	{"github.com/org/repo", "cmd/tool/v0", "v0"},
	{"github.com/org/repo", "cmd/tool/v1", "v1"},
	{"github.com/org/repo", "cmd/tool/v01", "v01"},
	{"github.com/org/repo", "cmd/tool/v2beta", "v2beta"},
	// Only a "/vN" suffix is dropped; `go install` keeps gopkg.in's ".vN".
	{"gopkg.in/tool.v3", ".", "tool.v3"},
	{"gopkg.in/tool.v3", "cmd/x/v2", "x"},
	// There's nothing before a single element to use instead.
	{"v2", ".", "v2"},
	{"v2", "v3", "v2"},
}

func TestBinaryName(t *testing.T) {
	for _, c := range binaryNameCases {
		pkg := path.Join(c.mod, c.dir)
		if got := BinaryName(pkg); got != c.want {
			t.Errorf("BinaryName(%q) = %q, want %q", pkg, got, c.want)
		}
	}
}

// TestBinaryNameMatchesGo compares BinaryName with the real go command.
func TestBinaryNameMatchesGo(t *testing.T) {
	goBin := filepath.Join(hostGoRoot(t), "bin", "go")
	env := Env(Options{CacheDir: t.TempDir(), GOOS: "linux", GOARCH: "arm64"})
	for _, c := range binaryNameCases {
		root := t.TempDir()
		dir := filepath.Join(root, filepath.FromSlash(c.dir))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module "+c.mod+"\n\ngo 1.24\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(goBin, "list", "-f", "{{.ImportPath}} {{.Target}}", ".")
		cmd.Dir, cmd.Env = dir, env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go list in %s of %s: %v\n%s", c.dir, c.mod, err, out)
		}
		pkg, target, _ := strings.Cut(strings.TrimSpace(string(out)), " ")
		if want := path.Join(c.mod, c.dir); pkg != want {
			t.Fatalf("go list reports import path %q, want %q", pkg, want)
		}
		goName := filepath.Base(target)
		if goName != c.want {
			t.Errorf("%s: go names the binary %q, test table says %q", pkg, goName, c.want)
		}
		if got := BinaryName(pkg); got != goName {
			t.Errorf("BinaryName(%q) = %q, go names it %q", pkg, got, goName)
		}
	}
}

func TestDefaultGoPrivate(t *testing.T) {
	for pkg, want := range map[string]string{
		"github.com/acme/lambdas/cmd/x": "github.com/acme",
		"github.com/acme":               "github.com/acme",
		"github.com":                    "",
		"gitlab.com/acme/x":             "",
		"":                              "",
	} {
		if got := DefaultGoPrivate(pkg); got != want {
			t.Errorf("DefaultGoPrivate(%q) = %q, want %q", pkg, got, want)
		}
	}
}

func TestEnvIsolation(t *testing.T) {
	t.Setenv("GOFLAGS", "-mod=vendor")
	t.Setenv("CGO_ENABLED", "1")
	t.Setenv("GIT_CONFIG_COUNT", "5")
	t.Setenv("GOPRIVATE", "corp.example.com")
	env := Env(Options{CacheDir: "/c", GOOS: "linux", GOARCH: "arm64", GoPrivate: []string{"github.com/acme"}, GitHubToken: "tok"})
	m := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		if _, dup := m[k]; dup {
			t.Errorf("duplicate env var %s", k)
		}
		m[k] = v
	}
	want := map[string]string{
		"GOFLAGS":          "-modcacherw",
		"CGO_ENABLED":      "0",
		"GOTOOLCHAIN":      "local",
		"GOENV":            "off",
		"GOWORK":           "off",
		"GOOS":             "linux",
		"GOARCH":           "arm64",
		"GOPRIVATE":        "github.com/acme,corp.example.com",
		"GIT_CONFIG_COUNT": "1",
		"GOMODCACHE":       filepath.Join("/c", "gomodcache"),
	}
	for k, v := range want {
		if m[k] != v {
			t.Errorf("%s = %q, want %q", k, m[k], v)
		}
	}
}

func TestEnvModuleDownloadSettings(t *testing.T) {
	get := func(o Options, key string) (string, bool) {
		for _, kv := range Env(o) {
			if k, v, _ := strings.Cut(kv, "="); k == key {
				return v, true
			}
		}
		return "", false
	}

	t.Setenv("GOPROXY", "") // restores the original value after the test
	os.Unsetenv("GOPROXY")
	if v, _ := get(Options{}, "GOPROXY"); v != "https://proxy.golang.org,direct" {
		t.Errorf("default GOPROXY = %q", v)
	}
	t.Setenv("GOPROXY", "https://proxy.example.com")
	if v, _ := get(Options{}, "GOPROXY"); v != "https://proxy.example.com" {
		t.Errorf("GOPROXY = %q, want the site's setting", v)
	}

	// Without a token, git must keep using its normal credentials.
	if v, ok := get(Options{}, "GIT_CONFIG_COUNT"); ok {
		t.Errorf("GIT_CONFIG_COUNT = %q without a token", v)
	}
	want := "url.https://x-access-token:tok@github.com/.insteadOf"
	if v, _ := get(Options{GitHubToken: "tok"}, "GIT_CONFIG_KEY_0"); v != want {
		t.Errorf("GIT_CONFIG_KEY_0 = %q, want %q", v, want)
	}
}

func TestRedactInErrors(t *testing.T) {
	token := "ghp_supersecret"
	dir := t.TempDir()
	// A fake go binary that echoes its environment to stderr and fails.
	goRoot := filepath.Join(dir, "goroot")
	os.MkdirAll(filepath.Join(goRoot, "bin"), 0o755)
	os.WriteFile(filepath.Join(goRoot, "bin", "go"), []byte("#!/bin/sh\nenv >&2\nexit 1\n"), 0o755)
	_, err := Build(context.Background(), Options{
		GoRoot: goRoot, CacheDir: dir, Target: "github.com/acme/x@v1.0.0",
		GOOS: "linux", GOARCH: "arm64", GitHubToken: token,
	})
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), token) {
		t.Fatalf("token leaked in error: %v", err)
	}
	if !strings.Contains(err.Error(), "x-access-token:***@github.com") {
		t.Fatalf("expected redacted git config in error, got: %v", err)
	}
}

// hostGoRoot finds a local toolchain for network tests.
func hostGoRoot(t *testing.T) string {
	if os.Getenv("GOLAMBDA_NETWORK_TESTS") == "" {
		t.Skip("set GOLAMBDA_NETWORK_TESTS=1 to run")
	}
	out, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		t.Skip("no go on PATH")
	}
	return strings.TrimSpace(string(out))
}

// Two golang/example commits that don't touch hello/.
const (
	helloA = "golang.org/x/example/hello@7f05d217867b"
	helloB = "golang.org/x/example/hello@53021d5c81c3"
)

func TestBuildRealModule(t *testing.T) {
	goRoot := hostGoRoot(t)
	cache := t.TempDir()
	opts := Options{GoRoot: goRoot, CacheDir: cache, Target: helloA, GOOS: "linux", GOARCH: "arm64", Tags: []string{"lambda.norpc"}}

	a, err := Build(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if a.BinaryName != "hello" || a.Module != "golang.org/x/example/hello" {
		t.Errorf("result = %+v", a)
	}
	if !strings.HasPrefix(a.ResolvedVersion, "v0.0.0-20250915201037-7f05d217867b") {
		t.Errorf("resolved version = %s", a.ResolvedVersion)
	}
	f, err := elf.NewFile(bytes.NewReader(a.Binary))
	if err != nil {
		t.Fatal(err)
	}
	if f.Machine != elf.EM_AARCH64 {
		t.Errorf("machine = %v", f.Machine)
	}
	bi, err := buildinfo.Read(bytes.NewReader(a.Binary))
	if err != nil {
		t.Fatal(err)
	}
	if bi.Main.Version != "(devel)" {
		t.Errorf("main version embedded: %s", bi.Main.Version)
	}

	// Same inputs, warm cache: identical bytes.
	again, err := Build(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a.Binary, again.Binary) {
		t.Error("rebuild differs")
	}

	// A different commit with identical hello/ code: identical bytes.
	opts.Target = helloB
	b, err := Build(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if b.ResolvedVersion == a.ResolvedVersion {
		t.Error("expected a different resolved version")
	}
	if !bytes.Equal(a.Binary, b.Binary) {
		t.Error("unchanged code at a new commit produced a different binary")
	}

	// Cold cache: identical bytes.
	opts.Target = helloA
	opts.CacheDir = t.TempDir()
	cold, err := Build(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a.Binary, cold.Binary) {
		t.Error("cold-cache build differs")
	}
}

func TestBuildErrors(t *testing.T) {
	goRoot := hostGoRoot(t)
	cache := t.TempDir()
	for target, want := range map[string]string{
		"golang.org/x/example/hello@0000000000aa":         "resolving",
		"golang.org/x/example/hello/reverse@7f05d217867b": "not a main package",
	} {
		_, err := Build(context.Background(), Options{GoRoot: goRoot, CacheDir: cache, Target: target, GOOS: "linux", GOARCH: "arm64"})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want containing %q", target, err, want)
		}
	}
	_, err := Build(context.Background(), Options{GoRoot: goRoot, CacheDir: cache, Target: helloA, GOOS: "linux", GOARCH: "bogus"})
	if err == nil || !strings.Contains(err.Error(), "unsupported GOOS/GOARCH") {
		t.Errorf("bogus arch: err = %v", err)
	}
}

func writeModule(t *testing.T, dir, msg string) string {
	t.Helper()
	pkg := filepath.Join(dir, "cmd", "handler")
	if err := os.MkdirAll(pkg, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module github.com/acme/local\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	src := "package main\n\nfunc main() { println(" + strconv.Quote(msg) + ") }\n"
	if err := os.WriteFile(filepath.Join(pkg, "main.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	return pkg
}

func TestBuildLocal(t *testing.T) {
	goRoot := hostGoRoot(t)
	cache := t.TempDir()
	dirA := writeModule(t, t.TempDir(), "hi")
	opts := Options{GoRoot: goRoot, CacheDir: cache, SourceDir: dirA, GOOS: "linux", GOARCH: "arm64"}
	a, err := Build(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if a.BinaryName != "handler" || a.Module != "github.com/acme/local" || a.ResolvedVersion != "" {
		t.Errorf("result = %+v", a)
	}
	if got := LocalModulePath(dirA); got != "github.com/acme/local" {
		t.Errorf("LocalModulePath = %q", got)
	}

	// The same code in another checkout location: identical bytes.
	opts.SourceDir = writeModule(t, t.TempDir(), "hi")
	b, err := Build(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a.Binary, b.Binary) {
		t.Error("same code in a different directory produced a different binary")
	}

	// Different code: different bytes.
	opts.SourceDir = writeModule(t, t.TempDir(), "bye")
	c, err := Build(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(a.Binary, c.Binary) {
		t.Error("changed code produced an identical binary")
	}

	// Module root is not a main package; a missing dir fails clearly.
	for dir, want := range map[string]string{
		filepath.Dir(filepath.Dir(dirA)):   "not a main package",
		filepath.Join(dirA, "nonexistent"): "no such file",
	} {
		opts.SourceDir = dir
		if err := os.WriteFile(filepath.Join(filepath.Dir(filepath.Dir(dirA)), "lib.go"), []byte("package local\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Build(context.Background(), opts); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want containing %q", dir, err, want)
		}
	}
}
