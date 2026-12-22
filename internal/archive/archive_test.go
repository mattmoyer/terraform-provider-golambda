package archive

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var fakeBinary = bytes.Repeat([]byte("\x7fELF fake binary contents "), 1000)

func TestBuildDeterministic(t *testing.T) {
	for _, args := range [][]string{nil, {"serve", "--flag=it's"}} {
		a, err := Build(fakeBinary, "handler", args)
		if err != nil {
			t.Fatal(err)
		}
		b, err := Build(append([]byte(nil), fakeBinary...), "handler", append([]string(nil), args...))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(a, b) {
			t.Fatalf("args=%q: two builds differ", args)
		}
	}
}

// Golden hashes catch accidental format changes. If you change the archive
// layout on purpose, bump FormatVersion and update these.
func TestBuildGolden(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"no-args", nil, "44c6a7fcfecd686e20382f47ebf251137b6e26514f077f195b75cd6a40b9057a"},
		{"args", []string{"serve", "--flag=it's"}, "95adaabf083b73b4d13a27342a31a75a51f4610f123f21438c41c8553fa3c1ca"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			z, err := Build(fakeBinary, "handler", c.args)
			if err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256(z)
			if got := hex.EncodeToString(sum[:]); got != c.want {
				t.Errorf("sha256 = %s, want %s", got, c.want)
			}
		})
	}
}

func TestBuildLayout(t *testing.T) {
	z, err := Build(fakeBinary, "handler", []string{"serve", "--name=it's here"})
	if err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(z), int64(len(z)))
	if err != nil {
		t.Fatal(err)
	}
	if len(zr.File) != 2 || zr.File[0].Name != "handler" || zr.File[1].Name != "bootstrap" {
		t.Fatalf("unexpected entries: %v", zr.File)
	}
	for _, f := range zr.File {
		if f.Mode().Perm() != 0o755 {
			t.Errorf("%s mode = %v", f.Name, f.Mode())
		}
		if len(f.Extra) != 0 {
			t.Errorf("%s has extra fields %x", f.Name, f.Extra)
		}
		if y := f.Modified.Year(); y != 1980 {
			t.Errorf("%s modified year = %d", f.Name, y)
		}
	}
	rc, err := zr.File[1].Open()
	if err != nil {
		t.Fatal(err)
	}
	script, _ := io.ReadAll(rc)
	want := "#!/bin/sh\nexec \"$LAMBDA_TASK_ROOT/handler\" 'serve' '--name=it'\\''s here'\n"
	if string(script) != want {
		t.Errorf("script =\n%s\nwant\n%s", script, want)
	}
}

func TestBuildBootstrapNameCollision(t *testing.T) {
	z, err := Build(fakeBinary, "bootstrap", []string{"x"})
	if err != nil {
		t.Fatal(err)
	}
	zr, _ := zip.NewReader(bytes.NewReader(z), int64(len(z)))
	if zr.File[0].Name != "bootstrap.bin" {
		t.Fatalf("binary entry = %s", zr.File[0].Name)
	}
}

// The binary name becomes a zip entry and part of a shell command, so anything
// that isn't a plain file name must be refused.
func TestBuildRejectsInvalidBinaryName(t *testing.T) {
	for _, name := range []string{"", ".", "..", "a/b", "/abs", `a\b`, "a\x00b"} {
		if _, err := Build(fakeBinary, name, []string{"serve"}); err == nil || !strings.Contains(err.Error(), "invalid binary name") {
			t.Errorf("Build with binary name %q: err = %v, want invalid binary name", name, err)
		}
	}
}

func TestBuildRejectsNUL(t *testing.T) {
	if _, err := Build(fakeBinary, "handler", []string{"a\x00b"}); err == nil {
		t.Fatal("expected error")
	}
}

func TestWriteFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sub", "out.zip")
	if err := WriteFile(p, []byte("one")); err != nil {
		t.Fatal(err)
	}
	st1, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if st1.Mode().Perm() != 0o644 {
		t.Errorf("mode = %v, want 0644", st1.Mode())
	}
	if err := WriteFile(p, []byte("one")); err != nil {
		t.Fatal(err)
	}
	// A rewrite would rename a new file into place. Comparing modification
	// times isn't enough: two quick writes can get the same timestamp.
	st2, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(st1, st2) {
		t.Error("identical write replaced the file")
	}
	if err := WriteFile(p, []byte("two")); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); string(b) != "two" {
		t.Errorf("content = %q", b)
	}
}

func TestWriteFileErrors(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := WriteFile(filepath.Join(file, "out.zip"), []byte("x")); err == nil {
		t.Error("writing below a regular file succeeded")
	}

	// The destination can't be replaced: report it, and clean up.
	dest := filepath.Join(dir, "out.zip")
	if err := os.MkdirAll(filepath.Join(dest, "child"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := WriteFile(dest, []byte("x")); err == nil {
		t.Error("replacing a directory succeeded")
	}
	leftovers, err := filepath.Glob(filepath.Join(dir, ".golambda-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(leftovers) != 0 {
		t.Errorf("temporary files left behind: %v", leftovers)
	}
}
