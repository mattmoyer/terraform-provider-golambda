package provider

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/mattmoyer/terraform-provider-golambda/internal/toolchain"
)

// These tests drive the provider through the plugin protocol, making the calls
// and consistency checks OpenTofu core makes. A fake toolchain is already
// installed in cache_dir, so they need neither network access nor tofu. The
// TestAcc tests cover the same paths with real builds.

const resourceType = "golambda_zip_archive"

// attrs holds attribute values. Absent attributes are null. Lists are []string,
// or []any if an element is unknown or null (nil).
type attrs map[string]any

var unknown = tftypes.UnknownValue

type harness struct {
	t     *testing.T
	srv   tfprotov6.ProviderServer
	typ   tftypes.Object
	cache string
	fake  string // the fake go command's replies and records
}

const fakeGoScript = `#!/bin/sh
dir='@DIR@'
echo "$1" >> "$dir/calls"
env > "$dir/env"
printf '%s\n' "$@" > "$dir/$1.args"
if [ -f "$dir/fail" ]; then
	cat "$dir/fail" >&2
	exit 1
fi
case "$1" in
list) cat "$dir/list.json" ;;
build)
	while [ "$1" != -o ]; do shift; done
	mkdir -p "$(dirname "$2")"
	cp "$dir/binary" "$2"
	;;
esac
`

const (
	testTarget  = "github.com/acme/lambdas/cmd/handler@0123456789ab"
	testVersion = "v0.0.0-20250915201037-0123456789ab"
)

// newHarness configures a provider with cache_dir and config.
func newHarness(t *testing.T, config attrs) *harness {
	t.Helper()
	// Don't let the developer's environment leak in.
	for _, k := range []string{"GITHUB_TOKEN", "GOPRIVATE"} {
		t.Setenv(k, os.Getenv(k)) // restores it after the test
		os.Unsetenv(k)
	}
	h := newUnconfiguredHarness(t)
	h.installGo(DefaultGoVersion)
	h.binary("binary-1")
	h.lists(testVersion)
	full := attrs{"cache_dir": h.cache}
	for k, v := range config {
		full[k] = v
	}
	requireNoDiags(t, h.configure(full))
	return h
}

func newUnconfiguredHarness(t *testing.T) *harness {
	t.Helper()
	srv, err := testProviders["golambda"]()
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, srv: srv, cache: t.TempDir(), fake: t.TempDir()}
	schema := h.schema()
	h.typ = schema.ResourceSchemas[resourceType].ValueType().(tftypes.Object)
	return h
}

func (h *harness) schema() *tfprotov6.GetProviderSchemaResponse {
	h.t.Helper()
	resp, err := h.srv.GetProviderSchema(context.Background(), &tfprotov6.GetProviderSchemaRequest{})
	if err != nil {
		h.t.Fatal(err)
	}
	requireNoDiags(h.t, resp.Diagnostics)
	return resp
}

func (h *harness) configure(config attrs) []*tfprotov6.Diagnostic {
	h.t.Helper()
	typ := h.schema().Provider.ValueType().(tftypes.Object)
	resp, err := h.srv.ConfigureProvider(context.Background(), &tfprotov6.ConfigureProviderRequest{Config: h.encode(typ, config)})
	if err != nil {
		h.t.Fatal(err)
	}
	return resp.Diagnostics
}

// changeCacheDir reconfigures the provider with a new cache_dir and returns the
// old one.
func (h *harness) changeCacheDir() string {
	h.t.Helper()
	old := h.cache
	h.cache = h.t.TempDir()
	h.installGo(DefaultGoVersion)
	requireNoDiags(h.t, h.configure(attrs{"cache_dir": h.cache}))
	return old
}

func (h *harness) installGo(version string) {
	h.t.Helper()
	bin := toolchain.GoBinary(filepath.Join(h.cache, "toolchains", toolchain.ModuleVersion(version, runtime.GOOS, runtime.GOARCH)))
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte(strings.ReplaceAll(fakeGoScript, "@DIR@", h.fake)), 0o755); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) write(name, content string) {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(h.fake, name), []byte(content), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

// binary sets what the next builds compile to.
func (h *harness) binary(content string) { h.write("binary", content) }

// lists sets the resolved version of the package `go list` reports.
func (h *harness) lists(version string) {
	h.t.Helper()
	b, err := json.Marshal(map[string]any{
		"ImportPath": "github.com/acme/lambdas/cmd/handler",
		"Name":       "main",
		"Module":     map[string]string{"Path": "github.com/acme/lambdas", "Version": version, "Dir": h.fake},
	})
	if err != nil {
		h.t.Fatal(err)
	}
	h.write("list.json", string(b))
}

func (h *harness) lines(name string) []string {
	h.t.Helper()
	b, err := os.ReadFile(filepath.Join(h.fake, name))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		h.t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

// builds returns how many times go build ran since the last call.
func (h *harness) builds() int {
	h.t.Helper()
	n := 0
	for _, c := range h.lines("calls") {
		if c == "build" {
			n++
		}
	}
	h.write("calls", "")
	return n
}

// goEnv returns a variable of the last go command's environment.
func (h *harness) goEnv(key string) string {
	h.t.Helper()
	for _, l := range h.lines("env") {
		if v, ok := strings.CutPrefix(l, key+"="); ok {
			return v
		}
	}
	return ""
}

func (h *harness) encode(typ tftypes.Object, a attrs) *tfprotov6.DynamicValue {
	h.t.Helper()
	var v tftypes.Value
	if a == nil {
		v = tftypes.NewValue(typ, nil)
	} else {
		vals := map[string]tftypes.Value{}
		for name, t := range typ.AttributeTypes {
			vals[name] = toValue(t, a[name])
		}
		for name := range a {
			if _, ok := typ.AttributeTypes[name]; !ok {
				h.t.Fatalf("no attribute %q", name)
			}
		}
		v = tftypes.NewValue(typ, vals)
	}
	dv, err := tfprotov6.NewDynamicValue(typ, v)
	if err != nil {
		h.t.Fatal(err)
	}
	return &dv
}

func toValue(typ tftypes.Type, v any) tftypes.Value {
	elems := []tftypes.Value{}
	switch list := v.(type) {
	case []string:
		for _, s := range list {
			elems = append(elems, tftypes.NewValue(tftypes.String, s))
		}
	case []any:
		for _, e := range list {
			elems = append(elems, tftypes.NewValue(tftypes.String, e))
		}
	default:
		return tftypes.NewValue(typ, v)
	}
	return tftypes.NewValue(typ, elems)
}

func (h *harness) decode(dv *tfprotov6.DynamicValue) attrs {
	h.t.Helper()
	v, err := dv.Unmarshal(h.typ)
	if err != nil {
		h.t.Fatal(err)
	}
	if v.IsNull() {
		return nil
	}
	var vals map[string]tftypes.Value
	if err := v.As(&vals); err != nil {
		h.t.Fatal(err)
	}
	out := attrs{}
	for name, val := range vals {
		switch {
		case !val.IsKnown():
			out[name] = unknown
		case val.IsNull():
		case val.Type().Is(tftypes.String):
			var s string
			err = val.As(&s)
			out[name] = s
		case val.Type().Is(tftypes.Number):
			var f big.Float
			err = val.As(&f)
			out[name], _ = f.Int64()
		default:
			var elems []tftypes.Value
			err = val.As(&elems)
			list, mixed := []string{}, []any{}
			for _, e := range elems {
				switch {
				case !e.IsKnown():
					mixed = append(mixed, unknown)
				case e.IsNull():
					mixed = append(mixed, nil)
				default:
					var s string
					err = errors.Join(err, e.As(&s))
					list, mixed = append(list, s), append(mixed, s)
				}
			}
			out[name] = list
			if len(list) != len(mixed) {
				out[name] = mixed
			}
		}
		if err != nil {
			h.t.Fatalf("%s: %v", name, err)
		}
	}
	return out
}

func equalAttr(a, b any) bool { return reflect.DeepEqual(a, b) }

func requireEqualAttrs(t *testing.T, what string, got, want attrs) {
	t.Helper()
	if (got == nil) != (want == nil) {
		t.Fatalf("%s = %v, want %v", what, got, want)
	}
	for _, m := range []attrs{got, want} {
		for name := range m {
			if !equalAttr(got[name], want[name]) {
				t.Fatalf("%s: %s = %v, want %v", what, name, got[name], want[name])
			}
		}
	}
}

func (h *harness) validate(config attrs) []*tfprotov6.Diagnostic {
	h.t.Helper()
	resp, err := h.srv.ValidateResourceConfig(context.Background(), &tfprotov6.ValidateResourceConfigRequest{
		TypeName: resourceType, Config: h.encode(h.typ, config),
	})
	if err != nil {
		h.t.Fatal(err)
	}
	return resp.Diagnostics
}

// tryPlan plans a change from prior to config. A nil config is a destroy.
func (h *harness) tryPlan(prior, config attrs) (attrs, []*tfprotov6.Diagnostic) {
	h.t.Helper()
	// Core proposes the configuration, with values the provider computed
	// earlier filling in what isn't configured.
	var proposed attrs
	if config != nil {
		proposed = attrs{}
		for _, a := range h.schema().ResourceSchemas[resourceType].Block.Attributes {
			if v, ok := config[a.Name]; ok {
				proposed[a.Name] = v
			} else if v, ok := prior[a.Name]; ok && a.Computed {
				proposed[a.Name] = v
			}
		}
	}
	resp, err := h.srv.PlanResourceChange(context.Background(), &tfprotov6.PlanResourceChangeRequest{
		TypeName:         resourceType,
		PriorState:       h.encode(h.typ, prior),
		ProposedNewState: h.encode(h.typ, proposed),
		Config:           h.encode(h.typ, config),
	})
	if err != nil {
		h.t.Fatal(err)
	}
	if hasError(resp.Diagnostics) {
		return nil, resp.Diagnostics
	}
	planned := h.decode(resp.PlannedState)
	// Core rejects a plan that contradicts the configuration.
	for name, v := range config {
		if !equalAttr(planned[name], v) {
			h.t.Fatalf("provider produced invalid plan: %s = %v, configured as %v", name, planned[name], v)
		}
	}
	return planned, resp.Diagnostics
}

func (h *harness) plan(prior, config attrs) attrs {
	h.t.Helper()
	planned, diags := h.tryPlan(prior, config)
	requireNoDiags(h.t, diags)
	return planned
}

func (h *harness) tryApply(prior, planned, config attrs) (attrs, []*tfprotov6.Diagnostic) {
	h.t.Helper()
	resp, err := h.srv.ApplyResourceChange(context.Background(), &tfprotov6.ApplyResourceChangeRequest{
		TypeName:     resourceType,
		PriorState:   h.encode(h.typ, prior),
		PlannedState: h.encode(h.typ, planned),
		Config:       h.encode(h.typ, config),
	})
	if err != nil {
		h.t.Fatal(err)
	}
	if hasError(resp.Diagnostics) {
		return h.decode(resp.NewState), resp.Diagnostics
	}
	state := h.decode(resp.NewState)
	// Core rejects a result that contradicts the plan.
	for name := range h.typ.AttributeTypes {
		if state != nil && planned[name] != any(unknown) && !equalAttr(state[name], planned[name]) {
			h.t.Fatalf("provider produced inconsistent result: %s = %v, planned as %v", name, state[name], planned[name])
		}
		if state[name] == any(unknown) {
			h.t.Fatalf("%s is still unknown after apply", name)
		}
	}
	return state, resp.Diagnostics
}

// deploy plans and applies config.
func (h *harness) deploy(prior, config attrs) attrs {
	h.t.Helper()
	state, diags := h.tryApply(prior, h.plan(prior, config), config)
	requireNoDiags(h.t, diags)
	return state
}

func (h *harness) read(state attrs) (attrs, []*tfprotov6.Diagnostic) {
	h.t.Helper()
	resp, err := h.srv.ReadResource(context.Background(), &tfprotov6.ReadResourceRequest{
		TypeName: resourceType, CurrentState: h.encode(h.typ, state),
	})
	if err != nil {
		h.t.Fatal(err)
	}
	return h.decode(resp.NewState), resp.Diagnostics
}

func hasError(diags []*tfprotov6.Diagnostic) bool {
	return slices.ContainsFunc(diags, func(d *tfprotov6.Diagnostic) bool { return d.Severity == tfprotov6.DiagnosticSeverityError })
}

func requireNoDiags(t *testing.T, diags []*tfprotov6.Diagnostic) {
	t.Helper()
	for _, d := range diags {
		t.Errorf("unexpected diagnostic: %s: %s", d.Summary, d.Detail)
	}
	if len(diags) > 0 {
		t.FailNow()
	}
}

// requireDiag checks for exactly one diagnostic and returns its detail.
func requireDiag(t *testing.T, diags []*tfprotov6.Diagnostic, severity tfprotov6.DiagnosticSeverity, attribute, summary string) string {
	t.Helper()
	if len(diags) != 1 {
		var got []string
		for _, d := range diags {
			got = append(got, d.Summary+": "+d.Detail)
		}
		t.Fatalf("diagnostics = %q, want one %q", got, summary)
	}
	d := diags[0]
	if d.Severity != severity || d.Summary != summary {
		t.Fatalf("diagnostic = %v %q (%s), want %v %q", d.Severity, d.Summary, d.Detail, severity, summary)
	}
	var want *tftypes.AttributePath
	if attribute != "" {
		want = tftypes.NewAttributePath().WithAttributeName(attribute)
	}
	if !d.Attribute.Equal(want) {
		t.Errorf("%s: attribute = %v, want %v", summary, d.Attribute, want)
	}
	return d.Detail
}

func requireError(t *testing.T, diags []*tfprotov6.Diagnostic, attribute, summary string) string {
	t.Helper()
	return requireDiag(t, diags, tfprotov6.DiagnosticSeverityError, attribute, summary)
}

func requireWarning(t *testing.T, diags []*tfprotov6.Diagnostic, summary string) string {
	t.Helper()
	return requireDiag(t, diags, tfprotov6.DiagnosticSeverityWarning, "", summary)
}

// readArchive returns the names and contents of a zip's entries.
func readArchive(t *testing.T, path string) map[string]string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(rc)
		if err != nil {
			t.Fatal(err)
		}
		out[f.Name] = string(data)
	}
	return out
}
