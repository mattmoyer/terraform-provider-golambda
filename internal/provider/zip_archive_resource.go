package provider

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-validators/listvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/resourcevalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/listdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/mattmoyer/terraform-provider-golambda/internal/archive"
	"github.com/mattmoyer/terraform-provider-golambda/internal/build"
	"github.com/mattmoyer/terraform-provider-golambda/internal/toolchain"
)

var (
	_ resource.Resource               = (*zipArchiveResource)(nil)
	_ resource.ResourceWithConfigure  = (*zipArchiveResource)(nil)
	_ resource.ResourceWithModifyPlan = (*zipArchiveResource)(nil)

	_ resource.ResourceWithConfigValidators = (*zipArchiveResource)(nil)
)

func newZipArchiveResource() resource.Resource { return &zipArchiveResource{} }

type zipArchiveResource struct {
	cfg *clientConfig
}

type zipArchiveModel struct {
	ID                 types.String `tfsdk:"id"`
	Target             types.String `tfsdk:"target"`
	SourceDir          types.String `tfsdk:"source_dir"`
	Args               types.List   `tfsdk:"args"`
	GoVersion          types.String `tfsdk:"go_version"`
	GOOS               types.String `tfsdk:"goos"`
	GOARCH             types.String `tfsdk:"goarch"`
	BuildTags          types.List   `tfsdk:"build_tags"`
	LDFlags            types.String `tfsdk:"ldflags"`
	OutputPath         types.String `tfsdk:"output_path"`
	OutputSHA256       types.String `tfsdk:"output_sha256"`
	OutputBase64SHA256 types.String `tfsdk:"output_base64sha256"`
	OutputSize         types.Int64  `tfsdk:"output_size"`
	ResolvedVersion    types.String `tfsdk:"resolved_version"`
}

func (r *zipArchiveResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_zip_archive"
}

var platformRE = regexp.MustCompile(`^[a-z0-9]+$`)

func (r *zipArchiveResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Builds a Go main package from a remote module or a local directory into a reproducible AWS Lambda zip archive. " +
			"The build runs during plan, so build failures fail the plan and the archive hash is known before apply.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				MarkdownDescription: "The archive's SHA-256 (hex).",
				Computed:            true,
			},
			"target": schema.StringAttribute{
				MarkdownDescription: "Package to build, as `<package>@<version>`, like `go install`. The version must be a commit hash or an exact semantic version. Exactly one of `target` and `source_dir` is required.",
				Optional:            true,
				Validators:          []validator.String{targetValidator{}},
			},
			"source_dir": schema.StringAttribute{
				MarkdownDescription: "Local directory of the main package to build, such as `\"${path.module}/../cmd/handler\"`. It must be inside a Go module whose `go.mod` and `go.sum` are complete. " +
					"Relative paths are relative to the working directory. Because there's no version to compare, the package is rebuilt on every plan, and the resource only changes when the archive bytes do.",
				Optional:   true,
				Validators: []validator.String{stringvalidator.LengthAtLeast(1)},
			},
			"args": schema.ListAttribute{
				MarkdownDescription: "Arguments to run the binary with. When set, `bootstrap` is a shell script that execs the binary (stored under its own name) with these arguments.",
				ElementType:         types.StringType,
				Optional:            true,
				Validators: []validator.List{
					listvalidator.NoNullValues(),
					listvalidator.ValueStringsAre(stringvalidator.RegexMatches(regexp.MustCompile(`^[^\x00]*$`), "must not contain NUL bytes")),
				},
			},
			"go_version": schema.StringAttribute{
				MarkdownDescription: "Go toolchain version, like `1.27.4`. Defaults to `" + DefaultGoVersion + "`; the default may change in new provider releases.",
				Optional:            true,
				Computed:            true,
				Default:             stringdefault.StaticString(DefaultGoVersion),
				Validators:          []validator.String{goVersionValidator{}},
			},
			"goos": schema.StringAttribute{
				MarkdownDescription: "Target `GOOS`. Defaults to `linux`.",
				Optional:            true,
				Computed:            true,
				Default:             stringdefault.StaticString("linux"),
				Validators:          []validator.String{stringvalidator.RegexMatches(platformRE, "must be a GOOS value")},
			},
			"goarch": schema.StringAttribute{
				MarkdownDescription: "Target `GOARCH`. Defaults to `arm64`.",
				Optional:            true,
				Computed:            true,
				Default:             stringdefault.StaticString("arm64"),
				Validators:          []validator.String{stringvalidator.RegexMatches(platformRE, "must be a GOARCH value")},
			},
			"build_tags": schema.ListAttribute{
				MarkdownDescription: "Build tags. Defaults to `[\"lambda.norpc\"]`.",
				ElementType:         types.StringType,
				Optional:            true,
				Computed:            true,
				Default:             listdefault.StaticValue(types.ListValueMust(types.StringType, []attr.Value{types.StringValue("lambda.norpc")})),
				Validators:          []validator.List{listvalidator.NoNullValues()},
			},
			"ldflags": schema.StringAttribute{
				MarkdownDescription: "Extra linker flags, appended to `" + build.FixedLDFlags + "`.",
				Optional:            true,
			},
			"output_path": schema.StringAttribute{
				MarkdownDescription: "Where to write the archive. Defaults to a path under the provider's `cache_dir` named after the archive's SHA-256, so it only changes when the contents do.",
				Optional:            true,
				Computed:            true,
				Validators:          []validator.String{stringvalidator.LengthAtLeast(1)},
			},
			"output_sha256": schema.StringAttribute{
				MarkdownDescription: "SHA-256 of the archive, hex encoded.",
				Computed:            true,
			},
			"output_base64sha256": schema.StringAttribute{
				MarkdownDescription: "SHA-256 of the archive, base64 encoded. Use this for `aws_lambda_function.source_code_hash`.",
				Computed:            true,
			},
			"output_size": schema.Int64Attribute{
				MarkdownDescription: "Size of the archive in bytes.",
				Computed:            true,
			},
			"resolved_version": schema.StringAttribute{
				MarkdownDescription: "The canonical module version the target's version resolved to, such as a pseudo-version for a commit hash. Null for `source_dir` builds.",
				Computed:            true,
			},
		},
	}
}

func (r *zipArchiveResource) ConfigValidators(context.Context) []resource.ConfigValidator {
	return []resource.ConfigValidator{
		resourcevalidator.ExactlyOneOf(path.MatchRoot("target"), path.MatchRoot("source_dir")),
	}
}

func (r *zipArchiveResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	cfg, ok := req.ProviderData.(*clientConfig)
	if !ok {
		resp.Diagnostics.AddError("Unexpected provider data", fmt.Sprintf("got %T", req.ProviderData))
		return
	}
	r.cfg = cfg
}

// ModifyPlan builds the archive during plan so failures surface before
// anyone approves an apply, and so the archive hash is known in the plan.
func (r *zipArchiveResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() || r.cfg == nil {
		return // destroy, or provider not configured yet
	}
	var plan zipArchiveModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	// If no configured value changed, the planned output_path is the one from
	// prior state, even when it isn't configured. Clear it so it isn't mistaken
	// for a path the user chose: a default path follows the new hash, and
	// another resource may be using the old one.
	var configuredPath types.String
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("output_path"), &configuredPath)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if configuredPath.IsNull() {
		plan.OutputPath = types.StringUnknown()
	}
	if configuredPath.IsUnknown() || !plan.inputsKnown() {
		// Depends on values that don't exist yet; build at apply.
		return
	}
	if !req.State.Raw.IsNull() {
		var state zipArchiveModel
		resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
		if resp.Diagnostics.HasError() {
			return
		}
		// A local source can change without any input changing, so it's
		// always rebuilt. If the bytes are the same, the planned values
		// match state and there's no diff. The same goes for a target whose
		// archive is missing or damaged: Read only warns if it can't restore
		// the file, so the failure has to be reported here.
		if !plan.isLocal() && plan.sameInputs(state, r.defaultOutputPath(state.OutputSHA256.ValueString())) && state.archiveIntact() {
			return // nothing to rebuild; computed values carry over from state
		}
	}

	art, diags := r.produce(ctx, plan)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	art.apply(&plan)
	resp.Diagnostics.Append(resp.Plan.Set(ctx, &plan)...)
}

func (r *zipArchiveResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan zipArchiveModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(r.buildForApply(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *zipArchiveResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan zipArchiveModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(r.buildForApply(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// buildForApply rebuilds (cheap with a warm Go build cache) and checks the
// result matches what the plan promised. It checks before writing, because
// another resource may be using the archive at the planned path.
func (r *zipArchiveResource) buildForApply(ctx context.Context, plan *zipArchiveModel) diag.Diagnostics {
	art, diags := r.build(ctx, *plan)
	if diags.HasError() {
		return diags
	}
	if want := plan.OutputSHA256; !want.IsUnknown() && !want.IsNull() && want.ValueString() != art.sha256 {
		diags.AddError("Non-reproducible build",
			fmt.Sprintf("Building %s for %s/%s with Go %s produced an archive with SHA-256 %s, but the plan expected %s. "+
				"The build is not reproducible across these runs (for example, the source, its dependencies or the Go toolchain differ between the plan and apply environments). Re-run the plan.",
				plan.source(), plan.GOOS.ValueString(), plan.GOARCH.ValueString(), plan.GoVersion.ValueString(), art.sha256, want.ValueString()))
		return diags
	}
	if diags.Append(art.write()...); diags.HasError() {
		return diags
	}
	art.apply(plan)
	return diags
}

// Read restores the archive file if it's missing (for example on a fresh
// worker), so dependents that read output_path find it. A failed rebuild
// doesn't fail the refresh: an orphaned resource whose source is gone must
// still be destroyable. For a resource still in configuration, ModifyPlan finds
// the archive missing too, retries the build and reports the error.
//
// An archive at the default path of a different cache_dir isn't restored: that
// directory may belong to another machine. ModifyPlan moves it to the current
// default path, or restores it if the configuration sets that path.
func (r *zipArchiveResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state zipArchiveModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || r.cfg == nil {
		return
	}
	if state.archiveIntact() || r.isOtherDefaultPath(state) {
		return
	}
	path := state.OutputPath.ValueString()
	tflog.Info(ctx, "archive missing or changed on disk; rebuilding", map[string]any{"path": path})

	// Keep a user-chosen path; a default path follows the (possibly new) hash.
	rebuild := state
	if path == r.defaultOutputPath(state.OutputSHA256.ValueString()) {
		rebuild.OutputPath = types.StringUnknown()
	}
	art, diags := r.produce(ctx, rebuild)
	if diags.HasError() {
		for _, d := range diags {
			resp.Diagnostics.AddWarning("Could not restore archive: "+d.Summary(),
				fmt.Sprintf("Rebuilding the missing archive at %s failed, so state is left unchanged and dependents that read output_path may not find the file.\n\n%s",
					path, d.Detail()))
		}
		return
	}
	resp.Diagnostics.Append(diags...)
	if state.isLocal() && art.sha256 != state.OutputSHA256.ValueString() {
		// The local source changed since the last apply. Leave state alone so
		// the plan shows the new archive as a change to this resource.
		return
	}
	if art.sha256 != state.OutputSHA256.ValueString() {
		resp.Diagnostics.AddWarning("Archive changed on rebuild",
			fmt.Sprintf("Rebuilding %s produced SHA-256 %s instead of %s recorded in state. Dependent resources will see the new hash.",
				state.source(), art.sha256, state.OutputSHA256.ValueString()))
	}
	art.apply(&state)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *zipArchiveResource) Delete(context.Context, resource.DeleteRequest, *resource.DeleteResponse) {
	// Nothing remote to delete. Output files and caches are left in place.
}

type artifact struct {
	path, sha256, base64sha256, resolvedVersion string
	size                                        int64
	data                                        []byte
}

// write writes the archive to its path.
func (a artifact) write() diag.Diagnostics {
	var diags diag.Diagnostics
	if err := archive.WriteFile(a.path, a.data); err != nil {
		diags.AddError("Failed to write archive", err.Error())
	}
	return diags
}

func (a artifact) apply(m *zipArchiveModel) {
	m.ID = types.StringValue(a.sha256)
	m.OutputPath = types.StringValue(a.path)
	m.OutputSHA256 = types.StringValue(a.sha256)
	m.OutputBase64SHA256 = types.StringValue(a.base64sha256)
	m.OutputSize = types.Int64Value(a.size)
	m.ResolvedVersion = types.StringValue(a.resolvedVersion)
	if a.resolvedVersion == "" {
		m.ResolvedVersion = types.StringNull()
	}
}

// produce builds the archive and writes it.
func (r *zipArchiveResource) produce(ctx context.Context, m zipArchiveModel) (artifact, diag.Diagnostics) {
	art, diags := r.build(ctx, m)
	if diags.HasError() {
		return artifact{}, diags
	}
	if diags.Append(art.write()...); diags.HasError() {
		return artifact{}, diags
	}
	return art, diags
}

// build fetches the toolchain and builds the binary and the archive, without
// writing the archive to its path.
func (r *zipArchiveResource) build(ctx context.Context, m zipArchiveModel) (artifact, diag.Diagnostics) {
	var diags diag.Diagnostics
	target, sourceDir := m.Target.ValueString(), m.SourceDir.ValueString()
	// pkg is used to choose GOPRIVATE: the target's package, or the local
	// module's path, whose private dependencies are often from the same owner.
	var pkg string
	if m.isLocal() {
		// Check before downloading a toolchain, and so a missing directory
		// isn't reported with the private-repository hint below.
		if fi, err := os.Stat(sourceDir); err != nil {
			diags.AddAttributeError(pathSourceDir, "Invalid source_dir", err.Error())
			return artifact{}, diags
		} else if !fi.IsDir() {
			diags.AddAttributeError(pathSourceDir, "Invalid source_dir", sourceDir+" is not a directory")
			return artifact{}, diags
		}
		pkg = build.LocalModulePath(sourceDir)
	} else {
		p, _, err := build.ParseTarget(target)
		if err != nil {
			diags.AddAttributeError(pathTarget, "Invalid target", err.Error())
			return artifact{}, diags
		}
		pkg = p
	}
	var args, tags []string
	diags.Append(m.Args.ElementsAs(ctx, &args, false)...)
	diags.Append(m.BuildTags.ElementsAs(ctx, &tags, false)...)
	if diags.HasError() {
		return artifact{}, diags
	}

	start := time.Now()
	goRoot, err := r.cfg.fetcher.Ensure(ctx, m.GoVersion.ValueString())
	if err != nil {
		diags.AddError("Failed to install Go toolchain", err.Error())
		return artifact{}, diags
	}

	goPrivate := r.cfg.goPrivate
	if goPrivate == nil && r.cfg.token != "" {
		if p := build.DefaultGoPrivate(pkg); p != "" {
			goPrivate = []string{p}
		}
	}
	res, err := build.Build(ctx, build.Options{
		GoRoot:      goRoot,
		CacheDir:    r.cfg.cacheDir,
		Target:      target,
		SourceDir:   sourceDir,
		GOOS:        m.GOOS.ValueString(),
		GOARCH:      m.GOARCH.ValueString(),
		Tags:        tags,
		LDFlags:     m.LDFlags.ValueString(),
		GitHubToken: r.cfg.token,
		GoPrivate:   goPrivate,
	})
	if err != nil {
		msg := err.Error()
		if r.cfg.token == "" && r.cfg.goPrivate == nil && build.DefaultGoPrivate(pkg) != "" {
			if m.isLocal() {
				msg += "\n\nIf " + pkg + " depends on private repositories, set GITHUB_TOKEN (or the provider's github_token) so they can be fetched directly from GitHub."
			} else {
				msg += "\n\nIf " + pkg + " is in a private repository, set GITHUB_TOKEN (or the provider's github_token) so it can be fetched directly from GitHub."
			}
		}
		diags.AddError("Go build failed", msg)
		return artifact{}, diags
	}

	zipBytes, err := archive.Build(res.Binary, res.BinaryName, args)
	if err != nil {
		diags.AddError("Failed to create archive", err.Error())
		return artifact{}, diags
	}
	sum := sha256.Sum256(zipBytes)
	art := artifact{
		sha256:          hex.EncodeToString(sum[:]),
		base64sha256:    base64.StdEncoding.EncodeToString(sum[:]),
		size:            int64(len(zipBytes)),
		resolvedVersion: res.ResolvedVersion,
		data:            zipBytes,
	}
	art.path = r.defaultOutputPath(art.sha256)
	if p := m.OutputPath; !p.IsUnknown() && !p.IsNull() {
		art.path = p.ValueString()
	}
	tflog.Info(ctx, "built lambda archive", map[string]any{
		"source": m.source(), "resolved_version": res.ResolvedVersion, "sha256": art.sha256,
		"path": art.path, "duration": time.Since(start).String(),
	})
	return art, diags
}

func (r *zipArchiveResource) defaultOutputPath(sha string) string {
	if sha == "" {
		return ""
	}
	return filepath.Join(r.cfg.cacheDir, "out", fmt.Sprintf("v%d", archive.FormatVersion), sha+".zip")
}

// isOtherDefaultPath reports whether state's output_path is a default path, but
// not the current one: it's from a different cache_dir or archive format
// version. It can't tell whether the path was also set in the configuration.
func (r *zipArchiveResource) isOtherDefaultPath(state zipArchiveModel) bool {
	path, sha := state.OutputPath.ValueString(), state.OutputSHA256.ValueString()
	if sha == "" || path == r.defaultOutputPath(sha) {
		return false
	}
	// The state may come from a machine with a different path separator.
	return regexp.MustCompile(`(^|[/\\])out[/\\]v[0-9]+[/\\]` + regexp.QuoteMeta(sha) + `\.zip$`).MatchString(path)
}

func (m zipArchiveModel) inputsKnown() bool {
	return !m.Target.IsUnknown() && !m.SourceDir.IsUnknown() && listKnown(m.Args) && !m.GoVersion.IsUnknown() &&
		!m.GOOS.IsUnknown() && !m.GOARCH.IsUnknown() && listKnown(m.BuildTags) &&
		!m.LDFlags.IsUnknown()
}

// listKnown reports whether l and all its elements are known. A known list can
// have unknown elements.
func listKnown(l types.List) bool {
	return !l.IsUnknown() && !slices.ContainsFunc(l.Elements(), attr.Value.IsUnknown)
}

// sameInputs reports whether m would build the same archive already in state.
func (m zipArchiveModel) sameInputs(state zipArchiveModel, stateDefaultPath string) bool {
	if !m.Target.Equal(state.Target) || !m.SourceDir.Equal(state.SourceDir) || !m.Args.Equal(state.Args) || !m.GoVersion.Equal(state.GoVersion) ||
		!m.GOOS.Equal(state.GOOS) || !m.GOARCH.Equal(state.GOARCH) || !m.BuildTags.Equal(state.BuildTags) ||
		!m.LDFlags.Equal(state.LDFlags) {
		return false
	}
	if m.OutputPath.IsUnknown() {
		// Unset in config: unchanged only if state was using the default.
		return state.OutputPath.ValueString() == stateDefaultPath
	}
	return m.OutputPath.Equal(state.OutputPath)
}

// archiveIntact reports whether the file at output_path is the archive
// recorded in state.
func (m zipArchiveModel) archiveIntact() bool {
	data, err := os.ReadFile(m.OutputPath.ValueString())
	return err == nil && sha256Hex(data) == m.OutputSHA256.ValueString()
}

func (m zipArchiveModel) isLocal() bool {
	return !m.SourceDir.IsNull() && m.SourceDir.ValueString() != ""
}

// source describes what's being built, for messages.
func (m zipArchiveModel) source() string {
	if m.isLocal() {
		return m.SourceDir.ValueString()
	}
	return m.Target.ValueString()
}

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

type targetValidator struct{}

func (targetValidator) Description(context.Context) string {
	return "must be <package>@<version> with a commit hash or exact semantic version"
}
func (v targetValidator) MarkdownDescription(ctx context.Context) string { return v.Description(ctx) }
func (targetValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if _, _, err := build.ParseTarget(req.ConfigValue.ValueString()); err != nil {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid target", err.Error())
	}
}

type goVersionValidator struct{}

func (goVersionValidator) Description(context.Context) string {
	return "must be a Go release version like 1.27.4 (no \"go\" prefix)"
}
func (v goVersionValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}
func (v goVersionValidator) ValidateString(ctx context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	s := req.ConfigValue.ValueString()
	if !toolchain.ValidVersion(strings.TrimPrefix(s, "go")) || strings.HasPrefix(s, "go") {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid go_version", fmt.Sprintf("%q %s", s, v.Description(ctx)))
	}
}

var (
	pathTarget    = path.Root("target")
	pathSourceDir = path.Root("source_dir")
)
