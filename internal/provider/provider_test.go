package provider

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const gitTokenKey = "GIT_CONFIG_KEY_0"

func tokenConfig(token string) string {
	if token == "" {
		return ""
	}
	return "url.https://x-access-token:" + token + "@github.com/.insteadOf"
}

func TestProviderCredentials(t *testing.T) {
	for name, c := range map[string]struct {
		env       string
		config    attrs
		target    string
		token     string
		goprivate string
	}{
		"no token":              {"", nil, testTarget, "", ""},
		"environment":           {"env-tok", nil, testTarget, "env-tok", "github.com/acme"},
		"attribute":             {"", attrs{"github_token": "tok"}, testTarget, "tok", "github.com/acme"},
		"attribute wins":        {"env-tok", attrs{"github_token": "tok"}, testTarget, "tok", "github.com/acme"},
		"unknown attribute":     {"env-tok", attrs{"github_token": unknown}, testTarget, "env-tok", "github.com/acme"},
		"token, not GitHub":     {"env-tok", nil, "example.com/x@v1.0.0", "env-tok", ""},
		"goprivate wins":        {"env-tok", attrs{"goprivate": []string{"a.com", "b.com/*"}}, testTarget, "env-tok", "a.com,b.com/*"},
		"empty goprivate":       {"env-tok", attrs{"goprivate": []string{}}, testTarget, "env-tok", ""},
		"unknown goprivate":     {"env-tok", attrs{"goprivate": unknown}, testTarget, "env-tok", "github.com/acme"},
		"goprivate, no token":   {"", attrs{"goprivate": []string{"a.com"}}, testTarget, "", "a.com"},
		"environment, unset by": {"env-tok", attrs{"github_token": ""}, testTarget, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, nil)
			if c.env != "" {
				t.Setenv("GITHUB_TOKEN", c.env)
			}
			config := attrs{"cache_dir": h.cache}
			for k, v := range c.config {
				config[k] = v
			}
			requireNoDiags(t, h.configure(config))
			if c.target != testTarget {
				h.write("list.json", `{"ImportPath":"example.com/x","Name":"main","Module":{"Path":"example.com/x","Version":"v1.0.0","Dir":"`+h.fake+`"}}`)
			}
			h.plan(nil, attrs{"target": c.target})
			if got := h.goEnv(gitTokenKey); got != tokenConfig(c.token) {
				t.Errorf("git config = %q, want %q", got, tokenConfig(c.token))
			}
			if got := h.goEnv("GOPRIVATE"); got != c.goprivate {
				t.Errorf("GOPRIVATE = %q, want %q", got, c.goprivate)
			}
		})
	}
}

// A local module's private dependencies are usually from its own owner.
func TestLocalModuleOwnerIsPrivate(t *testing.T) {
	h := newHarness(t, attrs{"github_token": "tok"})
	src := t.TempDir()
	writeFile(t, filepath.Join(src, "go.mod"), "module github.com/widgets/app\n")
	h.plan(nil, attrs{"source_dir": src})
	if got := h.goEnv("GOPRIVATE"); got != "github.com/widgets" {
		t.Errorf("GOPRIVATE = %q", got)
	}
}

func TestProviderCacheDir(t *testing.T) {
	h := newHarness(t, nil)

	// Relative paths are made absolute: go commands run in other directories.
	t.Chdir(filepath.Dir(h.cache))
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	requireNoDiags(t, h.configure(attrs{"cache_dir": filepath.Base(h.cache)}))
	planned := h.plan(nil, attrs{"target": testTarget})
	if want := filepath.Join(wd, filepath.Base(h.cache)) + "/"; !strings.HasPrefix(planned["output_path"].(string), want) {
		t.Errorf("output_path = %v, want it under %s", planned["output_path"], want)
	}

	// The default is golambda under the user cache directory.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", "")
	base, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	h.cache = filepath.Join(base, "golambda")
	h.installGo(DefaultGoVersion)
	for name, config := range map[string]attrs{"unset": {}, "empty": {"cache_dir": ""}, "unknown": {"cache_dir": unknown}} {
		requireNoDiags(t, h.configure(config))
		planned := h.plan(nil, attrs{"target": testTarget})
		if got, want := planned["output_path"], h.defaultPath(planned); got != want {
			t.Errorf("%s cache_dir: output_path = %v, want %v", name, got, want)
		}
	}
}

func TestProviderSchema(t *testing.T) {
	h := newUnconfiguredHarness(t)
	schema := h.schema()
	if len(schema.ResourceSchemas) != 1 || len(schema.DataSourceSchemas) != 0 {
		t.Errorf("resources = %v, data sources = %v", schema.ResourceSchemas, schema.DataSourceSchemas)
	}
	for _, a := range schema.Provider.Block.Attributes {
		if sensitive := a.Name == "github_token"; a.Sensitive != sensitive {
			t.Errorf("provider attribute %s: sensitive = %v", a.Name, a.Sensitive)
		}
	}
}
