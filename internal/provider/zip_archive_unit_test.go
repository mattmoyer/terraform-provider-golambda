package provider

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func with(base attrs, name string, v any) attrs {
	out := maps.Clone(base)
	out[name] = v
	return out
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// listFiles returns the paths under dir, or nil if it doesn't exist.
func listFiles(t *testing.T, dir string) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(dir, func(path string, _ fs.DirEntry, err error) error {
		files = append(files, path)
		return err
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// requireArchive checks that the outputs describe the file at output_path.
func requireArchive(t *testing.T, state attrs) {
	t.Helper()
	path, _ := state["output_path"].(string)
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(b)
	for name, want := range map[string]any{
		"id":                  hex.EncodeToString(sum[:]),
		"output_sha256":       hex.EncodeToString(sum[:]),
		"output_base64sha256": base64.StdEncoding.EncodeToString(sum[:]),
		"output_size":         int64(len(b)),
	} {
		if state[name] != want {
			t.Errorf("%s = %v, want %v", name, state[name], want)
		}
	}
}

func (h *harness) defaultPath(state attrs) string {
	return filepath.Join(h.cache, "out", "v1", state["output_sha256"].(string)+".zip")
}

func TestPlanBuildsWithDefaults(t *testing.T) {
	h := newHarness(t, nil)
	config := attrs{"target": testTarget}
	planned := h.plan(nil, config)

	requireArchive(t, planned)
	if got, want := planned["output_path"], h.defaultPath(planned); got != want {
		t.Errorf("output_path = %v, want %v", got, want)
	}
	if got := readArchive(t, planned["output_path"].(string)); !maps.Equal(got, map[string]string{"bootstrap": "binary-1"}) {
		t.Errorf("archive = %q", got)
	}
	for name, want := range map[string]any{
		"resolved_version": testVersion, "go_version": DefaultGoVersion,
		"goos": "linux", "goarch": "arm64", "build_tags": []string{"lambda.norpc"},
	} {
		if !equalAttr(planned[name], want) {
			t.Errorf("%s = %v, want %v", name, planned[name], want)
		}
	}
	if goos, goarch := h.goEnv("GOOS"), h.goEnv("GOARCH"); goos != "linux" || goarch != "arm64" {
		t.Errorf("built for %s/%s", goos, goarch)
	}
	if args := h.lines("build.args"); !slices.Contains(args, "-tags=lambda.norpc") {
		t.Errorf("go build args = %q", args)
	}

	// Everything is known at plan time, so apply returns exactly the plan.
	state, diags := h.tryApply(nil, planned, config)
	requireNoDiags(t, diags)
	requireEqualAttrs(t, "state", state, planned)
}

func TestPlanUsesEveryInput(t *testing.T) {
	h := newHarness(t, nil)
	h.installGo("1.26.0")
	out := filepath.Join(t.TempDir(), "sub", "fn.zip")
	planned := h.plan(nil, attrs{
		"target": testTarget, "args": []string{"serve", "it's"}, "go_version": "1.26.0",
		"goos": "freebsd", "goarch": "amd64", "build_tags": []string{"a", "b"},
		"ldflags": "-X main.v=1", "output_path": out,
	})
	requireArchive(t, planned)
	want := map[string]string{
		"handler":   "binary-1",
		"bootstrap": "#!/bin/sh\nexec \"$LAMBDA_TASK_ROOT/handler\" 'serve' 'it'\\''s'\n",
	}
	if got := readArchive(t, out); !maps.Equal(got, want) {
		t.Errorf("archive = %q, want %q", got, want)
	}
	if goos, goarch := h.goEnv("GOOS"), h.goEnv("GOARCH"); goos != "freebsd" || goarch != "amd64" {
		t.Errorf("built for %s/%s", goos, goarch)
	}
	args := h.lines("build.args")
	for _, want := range []string{"-tags=a,b", "-ldflags=-s -w -buildid= -X main.v=1"} {
		if !slices.Contains(args, want) {
			t.Errorf("go build args %q lack %q", args, want)
		}
	}
	if got := h.lines("get.args"); !slices.Contains(got, testTarget) {
		t.Errorf("go get args = %q", got)
	}
}

func TestPlanSkipsUnchangedTarget(t *testing.T) {
	h := newHarness(t, nil)
	for name, config := range map[string]attrs{
		"default path": {"target": testTarget},
		"custom path":  {"target": testTarget, "output_path": filepath.Join(t.TempDir(), "fn.zip")},
	} {
		state := h.deploy(nil, config)
		h.builds()
		requireEqualAttrs(t, name+" plan", h.plan(state, config), state)
		if n := h.builds(); n != 0 {
			t.Errorf("%s: an unchanged target was built %d times", name, n)
		}
	}
}

// damageArchive runs f with the archive in state missing, then corrupted.
func damageArchive(t *testing.T, state attrs, f func(t *testing.T)) {
	t.Helper()
	path := state["output_path"].(string)
	t.Run("missing", func(t *testing.T) {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		f(t)
	})
	t.Run("corrupted", func(t *testing.T) {
		writeFile(t, path, "junk")
		f(t)
	})
}

// These plan without refreshing first, as -refresh=false does, or after a
// refresh that only warned.
func TestPlanFailsWhenArchiveCannotBeRestored(t *testing.T) {
	h := newHarness(t, nil)
	config := attrs{"target": testTarget}
	state := h.deploy(nil, config)
	h.write("fail", "module lookup disabled")
	damageArchive(t, state, func(t *testing.T) {
		_, diags := h.tryPlan(state, config)
		if detail := requireError(t, diags, "", "Go build failed"); !strings.Contains(detail, "module lookup disabled") {
			t.Errorf("detail %q lacks go's message", detail)
		}

		refreshed, diags := h.read(state)
		requireWarning(t, diags, "Could not restore archive: Go build failed")
		_, diags = h.tryPlan(refreshed, config)
		requireError(t, diags, "", "Go build failed")
	})
}

func TestPlanRestoresArchive(t *testing.T) {
	h := newHarness(t, nil)
	for name, config := range map[string]attrs{
		"default path": {"target": testTarget},
		"custom path":  {"target": testTarget, "output_path": filepath.Join(t.TempDir(), "fn.zip")},
	} {
		t.Run(name, func(t *testing.T) {
			h.binary("binary-1")
			state := h.deploy(nil, config)
			damageArchive(t, state, func(t *testing.T) {
				requireEqualAttrs(t, "plan", h.plan(state, config), state)
				requireArchive(t, state)
			})

			// Different bytes are a change to the resource.
			h.binary("binary-2")
			damageArchive(t, state, func(t *testing.T) {
				planned := h.plan(state, config)
				if planned["output_sha256"] == state["output_sha256"] {
					t.Error("the plan doesn't show the new hash")
				}
				requireArchive(t, planned)
				if want, ok := config["output_path"]; ok && planned["output_path"] != want {
					t.Errorf("output_path = %v, want %v", planned["output_path"], want)
				} else if !ok && planned["output_path"] != h.defaultPath(planned) {
					t.Errorf("output_path = %v, want %v", planned["output_path"], h.defaultPath(planned))
				}
				updated, diags := h.tryApply(state, planned, config)
				requireNoDiags(t, diags)
				requireArchive(t, updated)
			})
		})
	}
}

func TestPlanRebuildsWhenAnyInputChanges(t *testing.T) {
	h := newHarness(t, nil)
	h.installGo("1.26.0")
	base := attrs{"target": testTarget}
	state := h.deploy(nil, base)
	for name, v := range map[string]any{
		"target":      "github.com/acme/lambdas/cmd/handler@ba9876543210",
		"args":        []string{"serve"},
		"go_version":  "1.26.0",
		"goos":        "freebsd",
		"goarch":      "amd64",
		"build_tags":  []string{},
		"ldflags":     "-X main.v=1",
		"output_path": filepath.Join(t.TempDir(), "fn.zip"),
	} {
		h.binary("binary for " + name)
		h.builds()
		planned := h.plan(state, with(base, name, v))
		if h.builds() != 1 {
			t.Errorf("changing %s didn't rebuild", name)
		}
		requireArchive(t, planned)
		if planned["output_sha256"] == state["output_sha256"] {
			t.Errorf("changing %s kept the old hash", name)
		}
	}
}

// A new commit that compiles to the same binary changes only resolved_version.
func TestPlanNewCommitSameBinary(t *testing.T) {
	h := newHarness(t, nil)
	state := h.deploy(nil, attrs{"target": testTarget})
	const next = "github.com/acme/lambdas/cmd/handler@ba9876543210"
	h.lists("v0.0.0-20250916000000-ba9876543210")
	want := with(with(state, "target", next), "resolved_version", "v0.0.0-20250916000000-ba9876543210")
	requireEqualAttrs(t, "plan", h.plan(state, attrs{"target": next}), want)
}

func TestLocalSourceIsRebuiltEveryPlan(t *testing.T) {
	h := newHarness(t, nil)
	src := t.TempDir()
	config := attrs{"source_dir": src}
	state := h.deploy(nil, config)
	requireArchive(t, state)
	if v, ok := state["resolved_version"]; ok {
		t.Errorf("resolved_version = %v, want null for source_dir", v)
	}

	h.builds()
	requireEqualAttrs(t, "unchanged plan", h.plan(state, config), state)
	if h.builds() != 1 {
		t.Error("an unchanged source_dir wasn't rebuilt")
	}

	h.binary("binary-2")
	planned := h.plan(state, config)
	if planned["output_sha256"] == state["output_sha256"] {
		t.Error("a source change wasn't planned")
	}
	requireArchive(t, planned)
}

// No configured value changes when a local source does, so the prior
// output_path must not be kept as if it were configured.
func TestLocalSourceChangeMovesDefaultPath(t *testing.T) {
	h := newHarness(t, nil)
	config := attrs{"source_dir": t.TempDir()}
	state := h.deploy(nil, config)

	h.binary("binary-2")
	planned := h.plan(state, config)
	requireArchive(t, planned)
	if planned["output_sha256"] == state["output_sha256"] {
		t.Fatal("the source change wasn't planned")
	}
	if got, want := planned["output_path"], h.defaultPath(planned); got != want {
		t.Errorf("planned output_path = %v, want %v", got, want)
	}
	requireArchive(t, state) // the old archive is untouched

	updated, diags := h.tryApply(state, planned, config)
	requireNoDiags(t, diags)
	requireEqualAttrs(t, "state", updated, planned)
	requireArchive(t, updated)
	requireArchive(t, state)
	requireEqualAttrs(t, "next plan", h.plan(updated, config), updated)
}

// Resources that build identical bytes share a default path, so changing one
// must not overwrite the other's archive.
func TestLocalSourceChangeKeepsSharedArchive(t *testing.T) {
	h := newHarness(t, nil)
	configX, configY := attrs{"source_dir": t.TempDir()}, attrs{"source_dir": t.TempDir()}
	x, y := h.deploy(nil, configX), h.deploy(nil, configY)
	if x["output_path"] != y["output_path"] {
		t.Fatalf("identical archives are at %v and %v", x["output_path"], y["output_path"])
	}

	// Only x's source changes. A plan alone writes the new archive.
	h.binary("binary-2")
	planned := h.plan(x, configX)
	requireArchive(t, y)

	x, diags := h.tryApply(x, planned, configX)
	requireNoDiags(t, diags)
	requireArchive(t, x)
	requireArchive(t, y)

	h.binary("binary-1")
	requireEqualAttrs(t, "y's plan", h.plan(y, configY), y)
	requireArchive(t, x)
}

func TestRemovingOutputPathRestoresDefault(t *testing.T) {
	h := newHarness(t, nil)
	for name, config := range map[string]attrs{
		"target":     {"target": testTarget},
		"source_dir": {"source_dir": t.TempDir()},
	} {
		t.Run(name, func(t *testing.T) {
			state := h.deploy(nil, with(config, "output_path", filepath.Join(t.TempDir(), "fn.zip")))
			planned := h.plan(state, config)
			requireEqualAttrs(t, "plan", planned, with(state, "output_path", h.defaultPath(state)))

			updated, diags := h.tryApply(state, planned, config)
			requireNoDiags(t, diags)
			requireArchive(t, updated)
			requireEqualAttrs(t, "next plan", h.plan(updated, config), updated)
		})
	}
}

// A default path follows cache_dir, and the old cache_dir is left alone: it may
// be another machine's.
func TestChangingCacheDirMovesDefaultPath(t *testing.T) {
	for source, config := range map[string]attrs{
		"target":     {"target": testTarget},
		"source_dir": {"source_dir": t.TempDir()},
	} {
		for name, damage := range map[string]func(t *testing.T, cache string) error{
			"old archive present": func(*testing.T, string) error { return nil },
			"old archive missing": func(_ *testing.T, cache string) error { return os.RemoveAll(filepath.Join(cache, "out")) },
			"old cache_dir gone":  func(_ *testing.T, cache string) error { return os.RemoveAll(cache) },
			"old cache_dir read-only": func(t *testing.T, cache string) error {
				t.Cleanup(func() { os.Chmod(cache, 0o755) }) // so it can be removed
				return errors.Join(os.RemoveAll(filepath.Join(cache, "out")), os.Chmod(cache, 0o555))
			},
		} {
			t.Run(source+", "+name, func(t *testing.T) {
				h := newHarness(t, nil)
				state := h.deploy(nil, config)
				old := h.changeCacheDir()
				if err := damage(t, old); err != nil {
					t.Fatal(err)
				}
				before := listFiles(t, old)

				refreshed, diags := h.read(state)
				requireNoDiags(t, diags)
				requireEqualAttrs(t, "refreshed state", refreshed, state)
				planned := h.plan(refreshed, config)
				requireEqualAttrs(t, "plan", planned, with(state, "output_path", h.defaultPath(state)))
				updated, diags := h.tryApply(refreshed, planned, config)
				requireNoDiags(t, diags)
				requireArchive(t, updated)

				refreshed, diags = h.read(updated)
				requireNoDiags(t, diags)
				requireEqualAttrs(t, "next plan", h.plan(refreshed, config), updated)
				if after := listFiles(t, old); !slices.Equal(after, before) {
					t.Errorf("files in the old cache_dir = %q, want %q", after, before)
				}
			})
		}
	}
}

// A configured path doesn't follow cache_dir, even if it looks like a default.
func TestChangingCacheDirKeepsConfiguredPath(t *testing.T) {
	for source, config := range map[string]attrs{
		"target":     {"target": testTarget},
		"source_dir": {"source_dir": t.TempDir()},
	} {
		for name, choose := range map[string]func(h *harness) string{
			"custom path":      func(*harness) string { return filepath.Join(t.TempDir(), "fn.zip") },
			"old default path": func(h *harness) string { return h.plan(nil, config)["output_path"].(string) },
		} {
			t.Run(source+", "+name, func(t *testing.T) {
				h := newHarness(t, nil)
				config := with(config, "output_path", choose(h))
				state := h.deploy(nil, config)
				h.changeCacheDir()
				if err := os.Remove(state["output_path"].(string)); err != nil {
					t.Fatal(err)
				}
				refreshed, diags := h.read(state)
				requireNoDiags(t, diags)
				requireEqualAttrs(t, "plan", h.plan(refreshed, config), state)
				requireArchive(t, state)
			})
		}
	}
}

// An output_path that isn't known yet must not be planned as the default path.
func TestPlanWithUnknownOutputPath(t *testing.T) {
	target, local := attrs{"target": testTarget}, attrs{"source_dir": t.TempDir()}
	oldPath := filepath.Join(t.TempDir(), "old.zip")
	for name, c := range map[string]struct {
		prior, config attrs // a nil prior is a create
	}{
		"create target":                       {nil, target},
		"create source_dir":                   {nil, local},
		"update target, was default path":     {target, target},
		"update target, was custom path":      {with(target, "output_path", oldPath), target},
		"update source_dir, was default path": {local, local},
		"update source_dir, was custom path":  {with(local, "output_path", oldPath), local},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, nil)
			var prior attrs
			if c.prior != nil {
				prior = h.deploy(nil, c.prior)
			}
			h.binary("binary-2") // for source_dir, the source changes too
			h.builds()
			planned := h.plan(prior, with(c.config, "output_path", unknown))
			if h.builds() != 0 {
				t.Error("built with an unknown output_path")
			}
			for _, out := range []string{"id", "output_path", "output_sha256", "output_base64sha256", "output_size", "resolved_version"} {
				if planned[out] != any(unknown) {
					t.Errorf("%s = %v, want unknown", out, planned[out])
				}
			}

			path := filepath.Join(t.TempDir(), "new.zip")
			config := with(c.config, "output_path", path)
			state, diags := h.tryApply(prior, with(planned, "output_path", path), config)
			requireNoDiags(t, diags)
			requireArchive(t, state)
			if got := readArchive(t, path)["bootstrap"]; got != "binary-2" {
				t.Errorf("bootstrap = %q", got)
			}
			if _, err := os.Stat(h.defaultPath(state)); !os.IsNotExist(err) {
				t.Errorf("the archive was also written to the default path (stat error: %v)", err)
			}
			requireEqualAttrs(t, "next plan", h.plan(state, config), state)
		})
	}
}

// If an input isn't known yet, the build waits for apply.
func TestPlanWithUnknownInput(t *testing.T) {
	h := newHarness(t, nil)
	src := t.TempDir()
	for name, final := range map[string]any{
		"target": testTarget, "source_dir": src, "args": []string{"serve"}, "go_version": DefaultGoVersion,
		"goos": "linux", "goarch": "arm64", "build_tags": []string{"a"}, "ldflags": "-X main.v=1",
	} {
		config := attrs{"target": testTarget}
		if name == "source_dir" {
			config = attrs{}
		}
		h.builds()
		planned := h.plan(nil, with(config, name, unknown))
		if h.builds() != 0 {
			t.Errorf("%s: built with an unknown input", name)
		}
		for _, out := range []string{"id", "output_path", "output_sha256", "output_base64sha256", "output_size", "resolved_version"} {
			if planned[out] != any(unknown) {
				t.Errorf("unknown %s: %s = %v, want unknown", name, out, planned[out])
			}
		}

		// By apply time, core has replaced the unknown input.
		state, diags := h.tryApply(nil, with(planned, name, final), with(config, name, final))
		requireNoDiags(t, diags)
		requireArchive(t, state)
		if got, want := state["output_path"], h.defaultPath(state); got != want {
			t.Errorf("%s: output_path = %v, want %v", name, got, want)
		}
	}
}

// A list can be known while one of its elements isn't.
func TestPlanWithUnknownListElement(t *testing.T) {
	for name, c := range map[string]struct {
		partial []any
		final   []string
		built   func(h *harness, state attrs) bool // whether the build used final
	}{
		"args": {[]any{"serve", unknown}, []string{"serve", "queue-1"}, func(h *harness, state attrs) bool {
			script := readArchive(h.t, state["output_path"].(string))["bootstrap"]
			return strings.HasSuffix(script, " 'serve' 'queue-1'\n")
		}},
		"build_tags": {[]any{unknown, "b"}, []string{"a", "b"}, func(h *harness, _ attrs) bool {
			return slices.Contains(h.lines("build.args"), "-tags=a,b")
		}},
	} {
		for _, action := range []string{"create", "update"} {
			t.Run(name+" "+action, func(t *testing.T) {
				h := newHarness(t, nil)
				config := attrs{"target": testTarget}
				var prior attrs
				if action == "update" {
					prior = h.deploy(nil, config)
				}
				h.builds()
				planned := h.plan(prior, with(config, name, c.partial))
				if h.builds() != 0 {
					t.Error("built with an unknown element")
				}
				for _, out := range []string{"id", "output_path", "output_sha256", "output_base64sha256", "output_size", "resolved_version"} {
					if planned[out] != any(unknown) {
						t.Errorf("%s = %v, want unknown", out, planned[out])
					}
				}

				state, diags := h.tryApply(prior, with(planned, name, c.final), with(config, name, c.final))
				requireNoDiags(t, diags)
				requireArchive(t, state)
				if !c.built(h, state) {
					t.Errorf("the archive wasn't built with %s = %q", name, c.final)
				}
			})
		}
	}
}

func TestDestroy(t *testing.T) {
	h := newHarness(t, nil)
	state := h.deploy(nil, attrs{"target": testTarget})
	h.write("fail", "the source is gone")
	planned := h.plan(state, nil)
	if planned != nil {
		t.Fatalf("destroy plan = %v", planned)
	}
	after, diags := h.tryApply(state, planned, nil)
	requireNoDiags(t, diags)
	if after != nil {
		t.Errorf("state after destroy = %v", after)
	}
}

// A failed rebuild must not stop a destroy plan, with or without a refresh
// first. (The normal plan that `tofu destroy` runs beforehand does fail if the
// resource is still in configuration; the provider can't tell it apart.)
func TestDestroyWithoutArchive(t *testing.T) {
	h := newHarness(t, nil)
	state := h.deploy(nil, attrs{"target": testTarget})
	h.write("fail", "the source is gone")
	damageArchive(t, state, func(t *testing.T) {
		refreshed, diags := h.read(state)
		requireWarning(t, diags, "Could not restore archive: Go build failed")
		for _, prior := range []attrs{state, refreshed} {
			after, diags := h.tryApply(prior, h.plan(prior, nil), nil)
			requireNoDiags(t, diags)
			if after != nil {
				t.Errorf("state after destroy = %v", after)
			}
		}
	})
}

func TestApplyRejectsDifferentArchive(t *testing.T) {
	h := newHarness(t, nil)
	config := attrs{"target": testTarget}
	planned := h.plan(nil, config)
	state := h.deploy(nil, config)

	h.binary("binary-2")
	_, diags := h.tryApply(nil, planned, config)
	detail := requireError(t, diags, "", "Non-reproducible build")
	for _, want := range []string{testTarget, "linux/arm64", DefaultGoVersion, planned["output_sha256"].(string)} {
		if !strings.Contains(detail, want) {
			t.Errorf("detail %q lacks %s", detail, want)
		}
	}

	update := with(config, "ldflags", "-X main.v=1")
	planned = h.plan(state, update)
	h.binary("binary-3")
	_, diags = h.tryApply(state, planned, update)
	requireError(t, diags, "", "Non-reproducible build")
}

// A rejected build must not touch the planned path: with the default path,
// another resource may be using the archive there.
func TestApplyRejectedArchiveIsNotWritten(t *testing.T) {
	for name, path := range map[string]string{"default path": "", "configured path": filepath.Join(t.TempDir(), "out.zip")} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, nil)
			config := attrs{"target": testTarget}
			if path != "" {
				config["output_path"] = path
			}
			other := h.deploy(nil, config)
			planned := h.plan(nil, config)
			if planned["output_path"] != other["output_path"] {
				t.Fatalf("planned output_path = %v, want the shared %v", planned["output_path"], other["output_path"])
			}
			before := listFiles(t, h.cache)

			h.binary("binary-2")
			_, diags := h.tryApply(nil, planned, config)
			requireError(t, diags, "", "Non-reproducible build")
			requireArchive(t, other)
			if after := listFiles(t, h.cache); !slices.Equal(after, before) {
				t.Errorf("cache_dir files after the rejected build = %v, want %v", after, before)
			}

			// The same goes for an update.
			_, diags = h.tryApply(other, planned, config)
			requireError(t, diags, "", "Non-reproducible build")
			requireArchive(t, other)
		})
	}
}

func TestUpdateAppliesPlan(t *testing.T) {
	h := newHarness(t, nil)
	state := h.deploy(nil, attrs{"target": testTarget})
	h.binary("binary-2")
	updated := h.deploy(state, attrs{"target": testTarget, "ldflags": "-X main.v=1"})
	requireArchive(t, updated)
	if updated["output_path"] == state["output_path"] {
		t.Error("the default output_path didn't follow the new hash")
	}
	if got := readArchive(t, updated["output_path"].(string))["bootstrap"]; got != "binary-2" {
		t.Errorf("bootstrap = %q", got)
	}
}

func TestPlanBuildFailure(t *testing.T) {
	remote := attrs{"target": testTarget}
	src := t.TempDir()
	writeFile(t, filepath.Join(src, "go.mod"), "module github.com/acme/local\n")
	other := t.TempDir()
	writeFile(t, filepath.Join(other, "go.mod"), "module example.com/local\n")
	for name, c := range map[string]struct {
		provider, config attrs
		hint             string
	}{
		"remote":             {nil, remote, "If github.com/acme/lambdas/cmd/handler is in a private repository, set GITHUB_TOKEN"},
		"local":              {nil, attrs{"source_dir": src}, "If github.com/acme/local depends on private repositories, set GITHUB_TOKEN"},
		"has token":          {attrs{"github_token": "tok"}, remote, ""},
		"has goprivate":      {attrs{"goprivate": []string{"github.com/acme"}}, remote, ""},
		"remote, not GitHub": {nil, attrs{"target": "example.com/x@v1.0.0"}, ""},
		"local, not GitHub":  {nil, attrs{"source_dir": other}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, c.provider)
			h.write("fail", "main.go:3: undefined: foo")
			_, diags := h.tryPlan(nil, c.config)
			detail := requireError(t, diags, "", "Go build failed")
			if !strings.Contains(detail, "main.go:3: undefined: foo") {
				t.Errorf("detail %q lacks the compiler's message", detail)
			}
			if c.hint != "" && !strings.Contains(detail, c.hint) {
				t.Errorf("detail %q lacks the hint %q", detail, c.hint)
			}
			if c.hint == "" && strings.Contains(detail, "GITHUB_TOKEN") {
				t.Errorf("detail %q has a misleading hint", detail)
			}
		})
	}
}

// A create that fails during apply must not leave anything in state.
func TestApplyBuildFailure(t *testing.T) {
	h := newHarness(t, nil)
	config := attrs{"target": testTarget}
	planned := h.plan(nil, config)
	h.write("fail", "network is down")
	state, diags := h.tryApply(nil, planned, config)
	requireError(t, diags, "", "Go build failed")
	if state != nil {
		t.Errorf("state after failed create = %v", state)
	}
}

func TestPlanBadSourceDir(t *testing.T) {
	h := newHarness(t, nil)
	file := filepath.Join(t.TempDir(), "main.go")
	writeFile(t, file, "package main\n")
	for dir, want := range map[string]string{
		file:              "is not a directory",
		file + "-missing": "no such file",
	} {
		_, diags := h.tryPlan(nil, attrs{"source_dir": dir})
		if detail := requireError(t, diags, "source_dir", "Invalid source_dir"); !strings.Contains(detail, want) {
			t.Errorf("detail = %q, want containing %q", detail, want)
		}
	}
	if h.lines("calls") != nil {
		t.Error("ran go for an unusable source_dir")
	}
}

func TestPlanToolchainFailure(t *testing.T) {
	h := newUnconfiguredHarness(t)
	// A cache_dir that can't hold toolchains fails before any download.
	writeFile(t, filepath.Join(h.cache, "toolchains"), "")
	requireNoDiags(t, h.configure(attrs{"cache_dir": h.cache}))
	_, diags := h.tryPlan(nil, attrs{"target": testTarget})
	if detail := requireError(t, diags, "", "Failed to install Go toolchain"); !strings.Contains(detail, DefaultGoVersion) {
		t.Errorf("detail %q lacks the Go version", detail)
	}
}

func TestPlanUnwritableOutput(t *testing.T) {
	h := newHarness(t, nil)
	file := filepath.Join(t.TempDir(), "file")
	writeFile(t, file, "")
	_, diags := h.tryPlan(nil, attrs{"target": testTarget, "output_path": filepath.Join(file, "fn.zip")})
	requireError(t, diags, "", "Failed to write archive")
}

func TestReadKeepsIntactArchive(t *testing.T) {
	h := newHarness(t, nil)
	state := h.deploy(nil, attrs{"target": testTarget})
	h.builds()
	got, diags := h.read(state)
	requireNoDiags(t, diags)
	requireEqualAttrs(t, "state", got, state)
	if h.builds() != 0 {
		t.Error("refresh rebuilt an intact archive")
	}
}

func TestReadRestoresArchive(t *testing.T) {
	h := newHarness(t, nil)
	src := t.TempDir()
	for name, config := range map[string]attrs{
		"target":              {"target": testTarget},
		"target, custom path": {"target": testTarget, "output_path": filepath.Join(t.TempDir(), "fn.zip")},
		"source_dir":          {"source_dir": src},
	} {
		state := h.deploy(nil, config)
		path := state["output_path"].(string)
		for damage, do := range map[string]func() error{
			"missing": func() error { return os.Remove(path) },
			"changed": func() error { return os.WriteFile(path, []byte("junk"), 0o644) },
		} {
			if err := do(); err != nil {
				t.Fatal(err)
			}
			got, diags := h.read(state)
			requireNoDiags(t, diags)
			requireEqualAttrs(t, name+", "+damage, got, state)
			requireArchive(t, got)
		}
	}
}

// The new hash is only visible to dependents if it reaches state.
func TestReadWarnsWhenTargetRebuildsDifferently(t *testing.T) {
	h := newHarness(t, nil)
	custom := filepath.Join(t.TempDir(), "fn.zip")
	for name, config := range map[string]attrs{
		"default path": {"target": testTarget},
		"custom path":  {"target": testTarget, "output_path": custom},
	} {
		h.binary("binary-1")
		state := h.deploy(nil, config)
		if err := os.Remove(state["output_path"].(string)); err != nil {
			t.Fatal(err)
		}
		h.binary("binary-2")
		got, diags := h.read(state)
		detail := requireWarning(t, diags, "Archive changed on rebuild")
		for _, want := range []string{testTarget, state["output_sha256"].(string), got["output_sha256"].(string)} {
			if !strings.Contains(detail, want) {
				t.Errorf("%s: detail %q lacks %s", name, detail, want)
			}
		}
		if got["output_sha256"] == state["output_sha256"] {
			t.Errorf("%s: state kept the old hash", name)
		}
		requireArchive(t, got)
		want := h.defaultPath(got)
		if name == "custom path" {
			want = custom
		}
		if got["output_path"] != want {
			t.Errorf("%s: output_path = %v, want %v", name, got["output_path"], want)
		}
	}
}

// For a local source, the plan is what reports the change.
func TestReadLeavesChangedLocalSourceToPlan(t *testing.T) {
	h := newHarness(t, nil)
	config := attrs{"source_dir": t.TempDir()}
	state := h.deploy(nil, config)
	if err := os.Remove(state["output_path"].(string)); err != nil {
		t.Fatal(err)
	}
	h.binary("binary-2")
	got, diags := h.read(state)
	requireNoDiags(t, diags)
	requireEqualAttrs(t, "state", got, state)
	if planned := h.plan(got, config); planned["output_sha256"] == state["output_sha256"] {
		t.Error("the plan doesn't show the change")
	}
}

// Refresh must succeed so a resource whose source is gone can be destroyed.
func TestReadFailedRebuildOnlyWarns(t *testing.T) {
	h := newHarness(t, nil)
	state := h.deploy(nil, attrs{"target": testTarget})
	path := state["output_path"].(string)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	h.write("fail", "repository not found")
	got, diags := h.read(state)
	detail := requireWarning(t, diags, "Could not restore archive: Go build failed")
	for _, want := range []string{path, "repository not found"} {
		if !strings.Contains(detail, want) {
			t.Errorf("detail %q lacks %q", detail, want)
		}
	}
	requireEqualAttrs(t, "state", got, state)
}

// Without a configured provider there's no cache_dir to build in, so planning
// and refreshing leave the values alone.
func TestUnconfiguredProviderDoesNotBuild(t *testing.T) {
	state := newHarness(t, nil).deploy(nil, attrs{"target": testTarget})
	if err := os.Remove(state["output_path"].(string)); err != nil {
		t.Fatal(err)
	}
	h := newUnconfiguredHarness(t)
	got, diags := h.read(state)
	requireNoDiags(t, diags)
	requireEqualAttrs(t, "state", got, state)
	if planned := h.plan(nil, attrs{"target": testTarget}); planned["output_sha256"] != any(unknown) {
		t.Errorf("planned output_sha256 = %v, want unknown", planned["output_sha256"])
	}
}

func TestValidateResourceConfig(t *testing.T) {
	h := newUnconfiguredHarness(t)
	base := attrs{"target": testTarget}
	for name, config := range map[string]attrs{
		"target":              base,
		"source_dir":          {"source_dir": "."},
		"unknown target":      {"target": unknown},
		"unknown go_version":  with(base, "go_version", unknown),
		"unknown output_path": with(base, "output_path", unknown),
		"unknown lists":       with(with(base, "args", unknown), "build_tags", unknown),
		"unknown elements":    with(with(base, "args", []any{"a", unknown}), "build_tags", []any{"a", unknown}),
		"everything": {
			"target": testTarget, "args": []string{"", "a b"}, "go_version": "1.28rc1", "goos": "linux", "goarch": "386",
			"build_tags": []string{}, "ldflags": "", "output_path": "fn.zip",
		},
	} {
		if diags := h.validate(config); len(diags) != 0 {
			t.Errorf("%s: %s: %s", name, diags[0].Summary, diags[0].Detail)
		}
	}
	for name, c := range map[string]struct {
		config  attrs
		summary string
		attr    string
	}{
		"no source":         {attrs{}, "Missing Attribute Configuration", ""},
		"both sources":      {with(base, "source_dir", "."), "Invalid Attribute Combination", "target"},
		"branch":            {attrs{"target": "github.com/acme/x@main"}, "Invalid target", "target"},
		"empty source_dir":  {attrs{"source_dir": ""}, "Invalid Attribute Value Length", "source_dir"},
		"empty output_path": {with(base, "output_path", ""), "Invalid Attribute Value Length", "output_path"},
		"null arg":          {with(base, "args", []any{"a", nil}), "Null List Value", "args"},
		"null build tag":    {with(base, "build_tags", []any{"a", nil}), "Null List Value", "build_tags"},
		"go prefix":         {with(base, "go_version", "go1.27.4"), "Invalid go_version", "go_version"},
		"go_version latest": {with(base, "go_version", "latest"), "Invalid go_version", "go_version"},
		"goos":              {with(base, "goos", "Linux"), "Invalid Attribute Value Match", "goos"},
		"goarch":            {with(base, "goarch", "arm64 "), "Invalid Attribute Value Match", "goarch"},
	} {
		t.Run(name, func(t *testing.T) {
			requireError(t, h.validate(c.config), c.attr, c.summary)
		})
	}
	if diags := h.validate(with(base, "args", []string{"ok", "a\x00b"})); !hasError(diags) {
		t.Error("a NUL byte in args was accepted")
	}
}
