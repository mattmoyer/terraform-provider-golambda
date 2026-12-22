package build

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// fakeGo is a GOROOT whose go command records how it was called and replies
// from files, so tests can check what Build asks for without a toolchain.
// The tests using hostGoRoot check that the real go command agrees.
type fakeGo struct {
	t    *testing.T
	root string
	dir  string
}

const fakeGoScript = `#!/bin/sh
dir='@DIR@'
echo "$1" >> "$dir/calls"
pwd -P > "$dir/$1.cwd"
printf '%s\n' "$@" > "$dir/$1.args"
if [ -f "$dir/$1.fail" ]; then
	cat "$dir/$1.fail" >&2
	exit 1
fi
case "$1" in
list) cat "$dir/list.json" ;;
build)
	while [ "$1" != -o ]; do shift; done
	mkdir -p "$(dirname "$2")"
	printf 'compiled' > "$2"
	;;
esac
`

func newFakeGo(t *testing.T) *fakeGo {
	t.Helper()
	g := &fakeGo{t: t, root: t.TempDir(), dir: t.TempDir()}
	if err := os.Mkdir(filepath.Join(g.root, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	script := strings.ReplaceAll(fakeGoScript, "@DIR@", g.dir)
	if err := os.WriteFile(filepath.Join(g.root, "bin", "go"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return g
}

func (g *fakeGo) write(name, content string) {
	g.t.Helper()
	if err := os.WriteFile(filepath.Join(g.dir, name), []byte(content), 0o644); err != nil {
		g.t.Fatal(err)
	}
}

// lists sets the package that `go list` reports.
func (g *fakeGo) lists(importPath, name, modPath, modVersion, modDir string) {
	g.t.Helper()
	b, err := json.Marshal(map[string]any{
		"ImportPath": importPath,
		"Name":       name,
		"Module":     map[string]string{"Path": modPath, "Version": modVersion, "Dir": modDir},
	})
	if err != nil {
		g.t.Fatal(err)
	}
	g.write("list.json", string(b))
}

func (g *fakeGo) lines(name string) []string {
	g.t.Helper()
	b, err := os.ReadFile(filepath.Join(g.dir, name))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		g.t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

func (g *fakeGo) build(o Options) (*Result, error) {
	o.GoRoot, o.CacheDir = g.root, g.dir
	if o.GOOS == "" {
		o.GOOS = "linux"
	}
	if o.GOARCH == "" {
		o.GOARCH = "arm64"
	}
	return Build(context.Background(), o)
}

func realPath(t *testing.T, p string) string {
	t.Helper()
	p, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestBuildRequiresOneSourceAndPlatform(t *testing.T) {
	valid := Options{Target: "github.com/acme/x@v1.0.0", GOOS: "linux", GOARCH: "arm64"}
	for name, c := range map[string]struct {
		change func(*Options)
		want   string
	}{
		"neither source": {func(o *Options) { o.Target = "" }, "exactly one of"},
		"both sources":   {func(o *Options) { o.SourceDir = "." }, "exactly one of"},
		"no GOOS":        {func(o *Options) { o.GOOS = "" }, "GOOS and GOARCH"},
		"no GOARCH":      {func(o *Options) { o.GOARCH = "" }, "GOOS and GOARCH"},
	} {
		o := valid
		c.change(&o)
		if _, err := Build(context.Background(), o); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want containing %q", name, err, c.want)
		}
	}
}

func TestBuildRemoteCommands(t *testing.T) {
	const version = "v0.0.0-20250915201037-7f05d217867b"
	for _, c := range []struct {
		pkg, mod, rel, name string
	}{
		{"github.com/acme/repo/cmd/handler", "github.com/acme/repo", "./cmd/handler", "handler"},
		{"github.com/acme/repo", "github.com/acme/repo", ".", "repo"},
		{"github.com/acme/repo/cmd/tool/v2", "github.com/acme/repo", "./cmd/tool/v2", "tool"},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newFakeGo(t)
			modDir := t.TempDir()
			g.lists(c.pkg, "main", c.mod, version, modDir)
			res, err := g.build(Options{Target: c.pkg + "@7f05d217867b"})
			if err != nil {
				t.Fatal(err)
			}
			if string(res.Binary) != "compiled" || res.BinaryName != c.name || res.Module != c.mod || res.ResolvedVersion != version {
				t.Errorf("result = %+v", res)
			}
			if got := g.lines("get.args"); !slices.Equal(got, []string{"get", c.pkg + "@7f05d217867b"}) {
				t.Errorf("get args = %q", got)
			}
			// Building from the module's own directory keeps its version out
			// of the binary.
			if got := g.lines("build.cwd")[0]; got != realPath(t, modDir) {
				t.Errorf("built in %s, want the module directory %s", got, modDir)
			}
			args := g.lines("build.args")
			for _, want := range []string{"-trimpath", "-buildvcs=false", "-mod=readonly", "-ldflags=" + FixedLDFlags} {
				if !slices.Contains(args, want) {
					t.Errorf("build args %q lack %s", args, want)
				}
			}
			if got := args[len(args)-1]; got != c.rel {
				t.Errorf("built %s, want %s", got, c.rel)
			}
			if slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "-tags") }) {
				t.Errorf("build args %q have -tags without any tags", args)
			}
		})
	}
}

func TestBuildTagsAndLDFlags(t *testing.T) {
	for _, c := range []struct {
		tags    []string
		ldflags string
		want    []string
	}{
		{[]string{"lambda.norpc"}, " ", []string{"-tags=lambda.norpc", "-ldflags=" + FixedLDFlags}},
		{[]string{"lambda.norpc", "prod"}, "  -X main.v=1 ", []string{"-tags=lambda.norpc,prod", "-ldflags=" + FixedLDFlags + " -X main.v=1"}},
	} {
		g := newFakeGo(t)
		g.lists("github.com/acme/x", "main", "github.com/acme/x", "v1.0.0", t.TempDir())
		if _, err := g.build(Options{Target: "github.com/acme/x@v1.0.0", Tags: c.tags, LDFlags: c.ldflags}); err != nil {
			t.Fatal(err)
		}
		args := g.lines("build.args")
		for _, want := range c.want {
			if !slices.Contains(args, want) {
				t.Errorf("tags %q, ldflags %q: build args %q lack %q", c.tags, c.ldflags, args, want)
			}
		}
	}
}

// Every step's failure stops the build and says what was being built.
func TestBuildReportsFailedStep(t *testing.T) {
	const target = "github.com/acme/x@v1.0.0"
	for step, c := range map[string]struct {
		remote string
		calls  []string
	}{
		"get":   {"resolving " + target + ": boom", []string{"get"}},
		"list":  {"loading " + target + ": boom", []string{"get", "list"}},
		"build": {"building " + target + ": boom", []string{"get", "list", "build"}},
	} {
		g := newFakeGo(t)
		g.lists("github.com/acme/x", "main", "github.com/acme/x", "v1.0.0", t.TempDir())
		g.write(step+".fail", "boom\n")
		if _, err := g.build(Options{Target: target}); err == nil || err.Error() != c.remote {
			t.Errorf("remote %s: err = %v, want %q", step, err, c.remote)
		}
		if got := g.lines("calls"); !slices.Equal(got, c.calls) {
			t.Errorf("remote %s: go commands = %q, want %q", step, got, c.calls)
		}
	}
	for step, verb := range map[string]string{"list": "loading ", "build": "building "} {
		g := newFakeGo(t)
		dir := writeModule(t, t.TempDir(), "hi")
		g.lists("github.com/acme/local/cmd/handler", "main", "github.com/acme/local", "", filepath.Dir(filepath.Dir(dir)))
		g.write(step+".fail", "boom\n")
		if _, err := g.build(Options{SourceDir: dir}); err == nil || err.Error() != verb+dir+": boom" {
			t.Errorf("local %s: err = %v", step, err)
		}
	}
}

// A command that fails silently still needs a usable message.
func TestBuildFailureWithoutOutput(t *testing.T) {
	g := newFakeGo(t)
	g.write("get.fail", "")
	if _, err := g.build(Options{Target: "github.com/acme/x@v1.0.0"}); err == nil || !strings.Contains(err.Error(), "exit status 1") {
		t.Errorf("err = %v, want the exit status", err)
	}
}

func TestBuildRejectsUnusablePackages(t *testing.T) {
	for name, c := range map[string]struct{ list, want string }{
		"library":    {`{"Name":"lib","Module":{"Path":"github.com/acme/x","Dir":"/m"}}`, "github.com/acme/x is package lib, not a main package"},
		"no module":  {`{"Name":"main"}`, "could not determine its module"},
		"no dir":     {`{"Name":"main","Module":{"Path":"github.com/acme/x"}}`, "could not determine its module"},
		"not JSON":   {`oops`, "parsing go list output"},
		"bad target": {`{}`, "must be a commit hash"},
	} {
		g := newFakeGo(t)
		g.write("list.json", c.list)
		target := "github.com/acme/x@v1.0.0"
		if name == "bad target" {
			target = "github.com/acme/x@main"
		}
		if _, err := g.build(Options{Target: target}); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want containing %q", name, err, c.want)
		}
		if g.lines("build.args") != nil {
			t.Errorf("%s: go build ran", name)
		}
	}
	g := newFakeGo(t)
	dir := writeModule(t, t.TempDir(), "hi")
	g.lists("github.com/acme/local/cmd/handler", "lib", "github.com/acme/local", "", dir)
	if _, err := g.build(Options{SourceDir: dir}); err == nil || !strings.Contains(err.Error(), "not a main package") {
		t.Errorf("local library: err = %v", err)
	}
}

func TestBuildLocalCommands(t *testing.T) {
	mod := t.TempDir()
	pkg := writeModule(t, mod, "hi")
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(pkg, link); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct{ dir, importPath, rel, binary string }{
		"nested":      {pkg, "github.com/acme/local/cmd/handler", "./cmd/handler", "handler"},
		"module root": {mod, "github.com/acme/local", ".", "local"},
		"symlink":     {link, "github.com/acme/local/cmd/handler", "./cmd/handler", "handler"},
	} {
		t.Run(name, func(t *testing.T) {
			g := newFakeGo(t)
			g.lists(c.importPath, "main", "github.com/acme/local", "", mod)
			res, err := g.build(Options{SourceDir: c.dir})
			if err != nil {
				t.Fatal(err)
			}
			if string(res.Binary) != "compiled" || res.BinaryName != c.binary || res.ResolvedVersion != "" {
				t.Errorf("result = %+v", res)
			}
			if got := g.lines("list.cwd")[0]; got != realPath(t, c.dir) {
				t.Errorf("listed in %s, want %s", got, c.dir)
			}
			if got := g.lines("build.cwd")[0]; got != realPath(t, mod) {
				t.Errorf("built in %s, want the module root %s", got, mod)
			}
			args := g.lines("build.args")
			if got := args[len(args)-1]; got != c.rel {
				t.Errorf("built %s, want %s", got, c.rel)
			}
			// -mod=readonly would ignore the module's vendor directory.
			if slices.Contains(args, "-mod=readonly") {
				t.Errorf("local build args %q override -mod", args)
			}
			if got := g.lines("calls"); !slices.Equal(got, []string{"list", "build"}) {
				t.Errorf("go commands = %q", got)
			}
		})
	}
}

func TestBuildLocalRejectsBadDir(t *testing.T) {
	pkg := writeModule(t, t.TempDir(), "hi")
	for dir, want := range map[string]string{
		filepath.Join(pkg, "missing"): "no such file",
		filepath.Join(pkg, "main.go"): "is not a directory",
	} {
		g := newFakeGo(t)
		if _, err := g.build(Options{SourceDir: dir}); err == nil || !strings.HasPrefix(err.Error(), "source_dir") || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want containing %q", dir, err, want)
		}
		if got := g.lines("calls"); got != nil {
			t.Errorf("%s: ran go %q", dir, got)
		}
	}
}

func TestLocalModulePath(t *testing.T) {
	mod := t.TempDir()
	pkg := writeModule(t, mod, "hi")
	for _, dir := range []string{pkg, mod} {
		if got := LocalModulePath(dir); got != "github.com/acme/local" {
			t.Errorf("LocalModulePath(%s) = %q", dir, got)
		}
	}
	if got := LocalModulePath(t.TempDir()); got != "" {
		t.Errorf("LocalModulePath outside a module = %q", got)
	}
}

func TestRedact(t *testing.T) {
	if got := Redact("a tok b tok", "tok"); got != "a *** b ***" {
		t.Errorf("Redact = %q", got)
	}
	if got := Redact("unchanged", ""); got != "unchanged" {
		t.Errorf("Redact with no secret = %q", got)
	}
}
