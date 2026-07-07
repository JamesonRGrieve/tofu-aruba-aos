// SPDX-License-Identifier: AGPL-3.0-or-later

package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	"github.com/JamesonRGrieve/tofu-aruba-aos/internal/aos"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var (
	_ resource.Resource                 = (*objectResource)(nil)
	_ resource.ResourceWithConfigure    = (*objectResource)(nil)
	_ resource.ResourceWithImportState  = (*objectResource)(nil)
	_ resource.ResourceWithUpgradeState = (*objectResource)(nil)
)

// schemaVersion is bumped whenever the persisted shape changes. v1 moved `body`
// from a monolithic JSON string to a per-key map of nested `{ json = string }`
// objects (each value the JSON encoding of that field) so the plan diffs per
// managed key and unmanaged device keys never render `→ null`. Modeling body as a
// map of nested objects (NOT a `map(string)`) is deliberate: Terraform validates a
// nested-object map PER ELEMENT, so the plan modifier can legally keep some keys at
// prior while taking others from config — a `map(string)` is validated whole-value
// and rejects the per-key merge. See UpgradeState.
const schemaVersion = 1

// NewObjectResource constructs the generic arubaos_object resource.
func NewObjectResource() resource.Resource { return &objectResource{} }

type objectResource struct {
	client *aos.Client
}

// objectModel is the state/plan shape for arubaos_object. `Body` is a per-key
// map of nested `{ json = string }` objects: each value is the compact JSON
// encoding of that field's value (scalar, array, or object), so the plan diffs one
// managed key at a time and the wire round-trip is type-exact. `DeleteBody` stays a
// plain string: it is a one-shot reset payload PUT verbatim on destroy
// (`delete_method = "PUT"`), never read back from the device nor reconciled, so it
// is not a subset-diffed object and suffers none of the churn the map atomization
// fixes.
type objectModel struct {
	ID           types.String `tfsdk:"id"`
	Path         types.String `tfsdk:"path"`
	CreatePath   types.String `tfsdk:"create_path"`
	DeleteMethod types.String `tfsdk:"delete_method"`
	DeleteBody   types.String `tfsdk:"delete_body"`
	Body         types.Map    `tfsdk:"body"`
}

func (r *objectResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_object"
}

func (r *objectResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Version: schemaVersion,
		MarkdownDescription: "A generic ArubaOS-Switch REST resource addressed by its `/rest/v8` path. " +
			"Covers 100% of the AOS-S API: any singleton (`system`, `stp`, `dns`, `lldp`) or " +
			"collection item (`vlans/40`, `vlans-ports/40-3`, `ports/5`, `snmp-server/communities/public`). " +
			"`body` declares only the keys this resource manages; device-returned keys outside `body` are " +
			"ignored for drift, so a subset declaration imports to 0-diff and never clobbers unmanaged fields.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Resource id — equal to `path`.",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"path": schema.StringAttribute{
				Required: true,
				MarkdownDescription: "Addressed resource path under `/rest/v8` (leading slash optional), " +
					"used for GET/PUT/DELETE. E.g. `vlans/40`, `system`, `vlans-ports/40-3`.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"create_path": schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "Collection path to POST to on create (e.g. `vlans` while `path` is `vlans/40`). " +
					"When unset, create is an idempotent PUT to `path`. Carry it in the import id " +
					"(`<path>|<create_path>`) so an imported resource matches config and lands at 0-diff.",
			},
			"delete_method": schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "How to destroy: `DELETE` (default), `PUT` (send `delete_body` to `path` — " +
					"reset a singleton to default), or `NONE` (no-op for un-deletable singletons). Carry it in the " +
					"import id (`<path>|<create_path>|<delete_method>`) to match config.",
			},
			"delete_body": schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: "JSON body PUT to `path` on destroy when `delete_method = \"PUT\"`. Import id field 4.",
			},
			"body": schema.MapNestedAttribute{
				Optional: true,
				Computed: true,
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"json": schema.StringAttribute{
							Required:            true,
							MarkdownDescription: "The JSON encoding of this field's value — a scalar (`\"IOT\"`, `40`, `true`), an array, or an object.",
						},
					},
				},
				MarkdownDescription: "The declared (managed) attributes, one map entry per top-level key, each a " +
					"`{ json = <jsonencode(value)> }` object — author it as " +
					"`{ for k, v in {…} : k => { json = jsonencode(v) } }`. Modeling it as a map of nested objects " +
					"(NOT a `map(string)`) is deliberate: Terraform validates a nested-object map PER ELEMENT, so the " +
					"subset plan modifier can legally keep each unmanaged key at its prior value (never `→ null`) while " +
					"taking only the genuinely-changed managed keys from config — one key at a time. State holds only " +
					"the managed keys (Read projects the live object down to them); a `map(string)` body would instead " +
					"be validated whole-value and reject the per-key merge. A declared subset that matches the live " +
					"object imports/re-plans to 0-diff; a changed key surfaces alone. AOS-S replaces the whole object " +
					"on PUT, so Update reconstructs the full device object (GET) and overlays the changed managed keys, " +
					"preserving unmanaged fields — never a bare partial write that would clobber them.",
				PlanModifiers: []planmodifier.Map{subsetSuppressMap{}},
			},
		},
	}
}

func (r *objectResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	client, ok := req.ProviderData.(*aos.Client)
	if !ok {
		resp.Diagnostics.AddError("Unexpected provider data",
			fmt.Sprintf("expected *aos.Client, got %T", req.ProviderData))
		return
	}
	r.client = client
}

// normPath ensures a leading slash.
func normPath(p string) string {
	p = strings.TrimSpace(p)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return p
}

// parentCollection returns the collection path for an item path by dropping the
// last segment: "/vlans-ports/58-41" -> "/vlans-ports", "/vlans/58" -> "/vlans".
// Returns "" for a top-level singleton (no parent).
func parentCollection(p string) string {
	i := strings.LastIndex(p, "/")
	if i <= 0 {
		return ""
	}
	return p[:i]
}

// ---------------------------------------------------------------------------
// body <-> JSON bridge. `body` is a map of nested `{ json = string }` objects:
// one entry per managed top-level key, each value the compact JSON encoding of
// that field's value. State holds ONLY the managed keys (Read projects the live
// object down to them), so the plan diffs per key with no `→ null`. AOS-S has no
// PATCH (PUT replaces the whole object), so Update reconstructs the full device
// object (GET) and overlays the managed keys before writing — a full-object PUT
// of just the managed keys would clobber the device's unmanaged fields.
// ---------------------------------------------------------------------------

// bodyElem is the nested object each body map entry holds: the JSON encoding of
// that field's value. A map of these (vs a map(string)) is what makes the body a
// NestedType, which Terraform validates PER ELEMENT — the property that lets the
// plan modifier legally keep some keys at prior while taking others from config.
type bodyElem struct {
	JSON types.String `tfsdk:"json"`
}

// bodyElemType is the attr.Type of a bodyElem, needed to build a types.Map value.
var bodyElemType = types.ObjectType{AttrTypes: map[string]attr.Type{"json": types.StringType}}

// bodyMap decodes the nested-object body value into a Go map of JSON fragments,
// extracting the `json` attribute of each element.
func bodyMap(ctx context.Context, v types.Map) (map[string]string, diag.Diagnostics) {
	var diags diag.Diagnostics
	out := map[string]string{}
	if v.IsNull() || v.IsUnknown() {
		return out, diags
	}
	elems := map[string]bodyElem{}
	diags.Append(v.ElementsAs(ctx, &elems, false)...)
	for k, e := range elems {
		out[k] = e.JSON.ValueString()
	}
	return out, diags
}

// bodyToJSON reconstructs the upstream JSON object from the body map, splicing
// each value in verbatim as a JSON fragment so types round-trip exactly. Errors
// if any value is not valid JSON.
func bodyToJSON(bm map[string]string) ([]byte, error) {
	obj := make(map[string]json.RawMessage, len(bm))
	for k, v := range bm {
		if !json.Valid([]byte(v)) {
			return nil, fmt.Errorf("body[%q] is not valid JSON: %s", k, v)
		}
		obj[k] = json.RawMessage(v)
	}
	return json.Marshal(obj)
}

// objectToBody converts a full upstream JSON object to a body map: every
// top-level key -> compact JSON encoding of its value.
func objectToBody(full []byte) (map[string]string, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(full, &obj); err != nil {
		return nil, err
	}
	out := make(map[string]string, len(obj))
	for k, raw := range obj {
		c, err := compactJSON(raw)
		if err != nil {
			return nil, err
		}
		out[k] = c
	}
	return out, nil
}

// tfBody wraps a Go body map as a nested-object types.Map value: each entry
// becomes a `{ json = <fragment> }` object.
func tfBody(ctx context.Context, bm map[string]string) (types.Map, diag.Diagnostics) {
	elems := make(map[string]bodyElem, len(bm))
	for k, v := range bm {
		elems[k] = bodyElem{JSON: types.StringValue(v)}
	}
	return types.MapValueFrom(ctx, bodyElemType, elems)
}

func (r *objectResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var m objectModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	bm, d := bodyMap(ctx, m.Body)
	resp.Diagnostics.Append(d...)
	if resp.Diagnostics.HasError() {
		return
	}
	body, jerr := bodyToJSON(bm)
	if jerr != nil {
		resp.Diagnostics.AddError("Invalid body", jerr.Error())
		return
	}
	var err error
	if !m.CreatePath.IsNull() && m.CreatePath.ValueString() != "" {
		// Explicit collection POST (e.g. /vlans).
		_, err = r.client.Post(normPath(m.CreatePath.ValueString()), body)
	} else {
		// Idempotent PUT to the item path; if the item doesn't exist yet
		// (AOS-S replies 404 to PUT on a not-yet-present collection item, e.g.
		// a new vlans-ports membership), fall back to POSTing the parent
		// collection. This makes the generic resource handle both upsert-PUT
		// singletons and POST-create collections without an explicit create_path.
		p := normPath(m.Path.ValueString())
		_, err = r.client.Put(p, body)
		if err != nil && aos.NotFound(err) {
			if parent := parentCollection(p); parent != "" {
				_, err = r.client.Post(parent, body)
			}
		}
	}
	if err != nil {
		resp.Diagnostics.AddError("AOS-S create failed", err.Error())
		return
	}
	m.ID = m.Path
	// Store the declared body verbatim so the create plan/state are consistent;
	// the next refresh (Read) replaces it with the full device object.
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

func (r *objectResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var m objectModel
	resp.Diagnostics.Append(req.State.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	raw, err := r.client.Get(normPath(m.Path.ValueString()))
	if err != nil {
		if aos.NotFound(err) {
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("AOS-S read failed", err.Error())
		return
	}
	// Project the live object down to the MANAGED keys — those already in prior
	// state — so state tracks only the declared keys and a steady-state plan diffs
	// per key with NO `→ null`. (A NestedType map's planned key set must equal
	// config's, so unmanaged keys must not live in state.) On a fresh import (no
	// prior keys) store the full object, so a subset config first drops the
	// unmanaged keys once (migration-style) and then settles to 0-diff.
	full, perr := objectToBody(raw)
	if perr != nil {
		resp.Diagnostics.AddError("AOS-S read: invalid JSON from device", perr.Error())
		return
	}
	managed, dmk := bodyMap(ctx, m.Body)
	resp.Diagnostics.Append(dmk...)
	if resp.Diagnostics.HasError() {
		return
	}
	stored := full
	if len(managed) > 0 {
		stored = make(map[string]string, len(managed))
		for k := range managed {
			if v, ok := full[k]; ok {
				stored[k] = v
			}
		}
	}
	bv, db := tfBody(ctx, stored)
	resp.Diagnostics.Append(db...)
	if resp.Diagnostics.HasError() {
		return
	}
	m.Body = bv
	m.ID = m.Path
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

func (r *objectResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var m objectModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	var prior objectModel
	resp.Diagnostics.Append(req.State.Get(ctx, &prior)...)
	if resp.Diagnostics.HasError() {
		return
	}

	planBM, dp := bodyMap(ctx, m.Body)
	resp.Diagnostics.Append(dp...)
	priorBM, dpr := bodyMap(ctx, prior.Body)
	resp.Diagnostics.Append(dpr...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Detect whether any managed key genuinely changed vs prior. planBM is exactly
	// the reconciled config keys (subsetSuppressMap keeps a subset-matched key at
	// prior and takes a genuinely-changed key from config); priorBM is the managed
	// keys held in prior state. An empty change set is a true no-op → skip the write.
	changed := false
	for k, pv := range planBM {
		if ov, ok := priorBM[k]; !ok || !jsonEqual(json.RawMessage(pv), json.RawMessage(ov)) {
			changed = true
			break
		}
	}
	if !changed {
		m.ID = m.Path
		resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
		return
	}

	// AOS-S has no PATCH: PUT REPLACES the whole object at `path`. State now tracks
	// ONLY the managed keys (Read projects the live object down), so neither prior
	// state nor the plan carries the device's unmanaged fields — a PUT of just the
	// managed keys would DROP them, exactly the clobber this refactor prevents. So
	// reconstruct the full object: GET the current live object, overlay the managed
	// (planned) keys onto it, and PUT that whole merged body. Unmanaged device fields
	// ride through untouched; the managed keys carry their new (or subset-kept prior)
	// values.
	raw, gerr := r.client.Get(normPath(m.Path.ValueString()))
	if gerr != nil {
		resp.Diagnostics.AddError("AOS-S update: read-before-write failed", gerr.Error())
		return
	}
	full, perr := objectToBody(raw)
	if perr != nil {
		resp.Diagnostics.AddError("AOS-S update: invalid JSON from device", perr.Error())
		return
	}
	for k, v := range planBM {
		full[k] = v
	}
	body, jerr := bodyToJSON(full)
	if jerr != nil {
		resp.Diagnostics.AddError("AOS-S update: cannot encode body", jerr.Error())
		return
	}
	if _, err := r.client.Put(normPath(m.Path.ValueString()), body); err != nil {
		resp.Diagnostics.AddError("AOS-S update failed", err.Error())
		return
	}
	m.ID = m.Path
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

func (r *objectResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var m objectModel
	resp.Diagnostics.Append(req.State.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	method := "DELETE"
	if !m.DeleteMethod.IsNull() && m.DeleteMethod.ValueString() != "" {
		method = strings.ToUpper(m.DeleteMethod.ValueString())
	}
	var err error
	switch method {
	case "NONE":
		// Singleton that cannot be deleted (e.g. /system); just drop from state.
	case "PUT":
		if m.DeleteBody.IsNull() {
			resp.Diagnostics.AddError("delete_method=PUT requires delete_body", "no reset body provided")
			return
		}
		_, err = r.client.Put(normPath(m.Path.ValueString()), []byte(m.DeleteBody.ValueString()))
	default: // DELETE
		_, err = r.client.Delete(normPath(m.Path.ValueString()))
		if err != nil && aos.NotFound(err) {
			err = nil // already gone
		}
	}
	if err != nil {
		resp.Diagnostics.AddError("AOS-S delete failed", err.Error())
	}
}

func (r *objectResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	// Import id is a pipe-delimited tuple so the imported state matches the
	// config's operational hints exactly (→ 0-diff, no spurious update/replace):
	//   <path>[|<create_path>[|<delete_method>[|<delete_body>]]]
	// Empty fields are treated as null. Body (a map) is populated on the following
	// Read with the full live object.
	parts := strings.Split(req.ID, "|")
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("path"), parts[0])...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), parts[0])...)
	setOpt := func(p string, i int) {
		if i < len(parts) && parts[i] != "" {
			resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root(p), parts[i])...)
		} else {
			resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root(p), types.StringNull())...)
		}
	}
	setOpt("create_path", 1)
	setOpt("delete_method", 2)
	setOpt("delete_body", 3)
	// body is Computed; the following Read populates it with the full live object
	// (no prior managed keys ⇒ Read stores the full object, then the subset config
	// drops the unmanaged keys once and settles to 0-diff).
	empty, _ := tfBody(ctx, map[string]string{})
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("body"), empty)...)
}

// objectModelV0 is the pre-v1 state shape: `body` was a single JSON string
// holding the full device object. Every other attribute is unchanged. See
// UpgradeState.
type objectModelV0 struct {
	ID           types.String `tfsdk:"id"`
	Path         types.String `tfsdk:"path"`
	CreatePath   types.String `tfsdk:"create_path"`
	DeleteMethod types.String `tfsdk:"delete_method"`
	DeleteBody   types.String `tfsdk:"delete_body"`
	Body         types.String `tfsdk:"body"`
}

// UpgradeState migrates v0 state (JSON-string `body`) to v1 (nested-object map
// `body`): the stored full-object JSON string is parsed into one `{ json = … }`
// entry per top-level key, each value the compact JSON of that field. On the next
// plan the subset modifier reconciles this full-object state down to the declared
// config keys (a one-time migration diff that drops the unmanaged keys), then
// settles to 0-diff. All non-body attributes (path, create_path, delete_method,
// delete_body, id) carry forward unchanged — the PriorSchema below must still
// declare every v0 attribute so they are read out of v0 state.
func (r *objectResource) UpgradeState(ctx context.Context) map[int64]resource.StateUpgrader {
	return map[int64]resource.StateUpgrader{
		0: {
			PriorSchema: &schema.Schema{
				Attributes: map[string]schema.Attribute{
					"id":            schema.StringAttribute{Computed: true},
					"path":          schema.StringAttribute{Required: true},
					"create_path":   schema.StringAttribute{Optional: true},
					"delete_method": schema.StringAttribute{Optional: true},
					"delete_body":   schema.StringAttribute{Optional: true},
					"body":          schema.StringAttribute{Required: true},
				},
			},
			StateUpgrader: func(ctx context.Context, req resource.UpgradeStateRequest, resp *resource.UpgradeStateResponse) {
				var old objectModelV0
				resp.Diagnostics.Append(req.State.Get(ctx, &old)...)
				if resp.Diagnostics.HasError() {
					return
				}
				bm, err := objectToBody([]byte(old.Body.ValueString()))
				if err != nil {
					resp.Diagnostics.AddError("AOS-S state upgrade: invalid v0 body JSON", err.Error())
					return
				}
				bv, d := tfBody(ctx, bm)
				resp.Diagnostics.Append(d...)
				if resp.Diagnostics.HasError() {
					return
				}
				resp.Diagnostics.Append(resp.State.Set(ctx, &objectModel{
					ID:           old.ID,
					Path:         old.Path,
					CreatePath:   old.CreatePath,
					DeleteMethod: old.DeleteMethod,
					DeleteBody:   old.DeleteBody,
					Body:         bv,
				})...)
			},
		},
	}
}

// ---------------------------------------------------------------------------
// subset plan modifier (map) — reconcile the declared managed keys against the
// managed keys held in prior state, PER KEY. Because `body` is a NestedType map,
// Terraform validates the plan element-by-element, so keeping some elements at
// their prior value while taking others from config is legal (each planned[k] is
// either config[k] or prior[k]) — the per-element merge a monolithic string
// forbade (there core rejects any whole-value that is neither config nor the
// exact prior). The result: the planned body is EXACTLY the declared config keys;
// a declared key that is a recursive value-subset of the prior value stays at prior
// (0-diff adoption/import/upgrade); only a genuinely-changed declared key surfaces —
// one key at a time. Unmanaged keys are kept out of state by Read's projection, so
// they never render `→ null` on a steady-state plan; the Update PUT reconstructs the
// full device object (GET) so those unmanaged fields are still preserved on the wire.
// ---------------------------------------------------------------------------

type subsetSuppressMap struct{}

func (subsetSuppressMap) Description(context.Context) string {
	return "Keep unmanaged and subset-matched keys at their prior value; diff only genuinely-changed declared keys."
}
func (subsetSuppressMap) MarkdownDescription(context.Context) string {
	return (subsetSuppressMap{}).Description(nil)
}

func (subsetSuppressMap) PlanModifyMap(ctx context.Context, req planmodifier.MapRequest, resp *planmodifier.MapResponse) {
	if req.StateValue.IsNull() || req.StateValue.IsUnknown() {
		return // create — nothing to reconcile against
	}
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	prior, dp := bodyMap(ctx, req.StateValue)
	cfg, dc := bodyMap(ctx, req.ConfigValue)
	resp.Diagnostics.Append(dp...)
	resp.Diagnostics.Append(dc...)
	if resp.Diagnostics.HasError() {
		return
	}
	mv, d := tfBody(ctx, reconcileBody(prior, cfg))
	resp.Diagnostics.Append(d...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.PlanValue = mv
}

// reconcileBody produces the planned body: exactly the DECLARED (config) keys —
// never prior's extras — so the map's key set equals config's (Terraform rejects a
// planned map whose element count differs from config). For each declared key it
// keeps the prior value when the config value is a recursive value-subset of it (no
// real change — this preserves a thin declared object/array that omits server-
// assigned metadata), else it takes the config value. Each planned[k] is therefore
// config[k] or prior[k] — which a NestedType map validates PER ELEMENT (a plain
// map(string) would be rejected whole-value). Unmanaged keys stay out of state via
// Read's projection, so they never render `→ null` on a steady-state plan; the
// Update PUT re-fetches them from the device to avoid clobbering them on the wire.
func reconcileBody(prior, cfg map[string]string) map[string]string {
	out := make(map[string]string, len(cfg))
	for k, cv := range cfg {
		if pv, ok := prior[k]; ok && subsetRaw(json.RawMessage(cv), json.RawMessage(pv)) {
			out[k] = pv
		} else {
			out[k] = cv
		}
	}
	return out
}

// subsetRaw decodes two raw JSON values and reports whether cfg is a recursive
// value-subset of prior. This lets a declared object that omits server-assigned
// metadata (e.g. a vlan declaring only vlan_id/name while the device adds
// uri/type/is_voice_enabled) still match its live counterpart, so the managed
// key stays 0-diff.
func subsetRaw(cfg, prior json.RawMessage) bool {
	var cv, pv any
	if json.Unmarshal(cfg, &cv) != nil || json.Unmarshal(prior, &pv) != nil {
		return false
	}
	return subsetValue(cv, pv)
}

// subsetValue reports whether the decoded config value is a recursive value-subset
// of the decoded prior value. Objects: every cfg key must subset-match prior's.
// Arrays: equal length, element-wise subset. Scalars: structural equality.
func subsetValue(cfg, prior any) bool {
	switch c := cfg.(type) {
	case map[string]any:
		p, ok := prior.(map[string]any)
		if !ok {
			return false
		}
		for k, cval := range c {
			pval, ok := p[k]
			if !ok || !subsetValue(cval, pval) {
				return false
			}
		}
		return true
	case []any:
		p, ok := prior.([]any)
		if !ok || len(p) != len(c) {
			return false
		}
		for i := range c {
			if !subsetValue(c[i], p[i]) {
				return false
			}
		}
		return true
	default:
		return reflect.DeepEqual(cfg, prior)
	}
}

// jsonEqual compares two raw JSON values structurally (object-key-order
// insensitive), so a re-serialization difference is not mistaken for a change.
func jsonEqual(a, b json.RawMessage) bool {
	var av, bv any
	if json.Unmarshal(a, &av) != nil || json.Unmarshal(b, &bv) != nil {
		return false
	}
	return reflect.DeepEqual(av, bv)
}

// compactJSON re-serializes raw JSON in compact, key-sorted-by-encoder form.
func compactJSON(raw []byte) (string, error) {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return "", err
	}
	out, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(out), nil
}
