// SPDX-License-Identifier: AGPL-3.0-or-later

package provider

import (
	"encoding/json"
	"sort"
	"testing"
)

func sortedKeys(m map[string]string) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

// reconcileBody produces the planned body: EXACTLY the declared (config) keys (a
// NestedType map's planned key set must equal config's — unmanaged keys are dropped,
// and kept out of state by Read's projection). For each declared key it keeps the
// prior value on a recursive value-subset match (0-diff, incl. a thin object/array
// that omits server metadata), else takes config. Each planned[k] is config[k] or
// prior[k] — legal per element for a NestedType map. Unmanaged device fields are not
// in the result; the Update PUT re-fetches them from the device so the whole-object
// write does not clobber them.
func TestReconcileBody(t *testing.T) {
	cases := []struct {
		name       string
		prior, cfg map[string]string
		want       map[string]string
	}{
		{
			name:  "config subset — declared keys keep prior; unmanaged NOT in result (dropped)",
			prior: map[string]string{"vlan_id": `40`, "name": `"IOT"`, "uri": `"/vlans/40"`, "type": `"VT_STATIC"`, "is_voice_enabled": `false`},
			cfg:   map[string]string{"vlan_id": `40`, "name": `"IOT"`},
			want:  map[string]string{"vlan_id": `40`, "name": `"IOT"`},
		},
		{
			name:  "declared scalar changed — that key takes config; only declared keys present",
			prior: map[string]string{"vlan_id": `40`, "name": `"IOT-OLD"`, "uri": `"/vlans/40"`},
			cfg:   map[string]string{"vlan_id": `40`, "name": `"IOT"`},
			want:  map[string]string{"vlan_id": `40`, "name": `"IOT"`},
		},
		{
			name:  "thin nested object subset of live (server metadata) — key kept at prior full value",
			prior: map[string]string{"default_gateway": `{"version":"IAV_IP_V4","octets":"192.168.2.1"}`, "name": `"sw"`},
			cfg:   map[string]string{"default_gateway": `{"octets":"192.168.2.1"}`, "name": `"sw"`},
			want:  map[string]string{"default_gateway": `{"version":"IAV_IP_V4","octets":"192.168.2.1"}`, "name": `"sw"`},
		},
		{
			name:  "nested object value drift — that key takes config (only declared keys present)",
			prior: map[string]string{"default_gateway": `{"version":"IAV_IP_V4","octets":"192.168.2.1"}`, "uri": `"/system"`},
			cfg:   map[string]string{"default_gateway": `{"version":"IAV_IP_V4","octets":"192.168.2.254"}`},
			want:  map[string]string{"default_gateway": `{"version":"IAV_IP_V4","octets":"192.168.2.254"}`},
		},
		{
			name:  "declared list grows — that key takes config (only declared keys present)",
			prior: map[string]string{"tagged": `[40,50]`, "uri": `"/vlans-ports/Trk1"`},
			cfg:   map[string]string{"tagged": `[40,50,58,82]`},
			want:  map[string]string{"tagged": `[40,50,58,82]`},
		},
		{
			name:  "newly declared key not on device — taken from config",
			prior: map[string]string{"name": `"sw"`},
			cfg:   map[string]string{"name": `"sw"`, "location": `"rack-3"`},
			want:  map[string]string{"name": `"sw"`, "location": `"rack-3"`},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := reconcileBody(tc.prior, tc.cfg)
			if len(got) != len(tc.want) {
				t.Fatalf("reconcileBody() keys=%v, want=%v", sortedKeys(got), sortedKeys(tc.want))
			}
			for k, wv := range tc.want {
				gv, ok := got[k]
				if !ok || !jsonEqual(json.RawMessage(gv), json.RawMessage(wv)) {
					t.Fatalf("reconcileBody()[%q] = %q, want %q", k, gv, wv)
				}
			}
		})
	}
}

// objectToBody splits a full object into per-key JSON fragments; bodyToJSON
// reassembles them type-exactly. The round-trip must be structurally identical.
func TestObjectBodyRoundTrip(t *testing.T) {
	full := `{"name":"IOT","vlan_id":40,"is_voice_enabled":false,"type":"VT_STATIC","tagged":[40,50,58]}`
	bm, err := objectToBody([]byte(full))
	if err != nil {
		t.Fatalf("objectToBody: %v", err)
	}
	for k, want := range map[string]string{"name": `"IOT"`, "vlan_id": `40`, "is_voice_enabled": `false`, "type": `"VT_STATIC"`} {
		if !jsonEqual(json.RawMessage(bm[k]), json.RawMessage(want)) {
			t.Fatalf("objectToBody[%q] = %q, want %q", k, bm[k], want)
		}
	}
	out, err := bodyToJSON(bm)
	if err != nil {
		t.Fatalf("bodyToJSON: %v", err)
	}
	if !jsonEqual(json.RawMessage(out), json.RawMessage(full)) {
		t.Fatalf("round-trip mismatch:\n got  %s\n want %s", out, full)
	}
	if _, err := bodyToJSON(map[string]string{"bad": `not-json`}); err == nil {
		t.Fatalf("bodyToJSON should reject a non-JSON value")
	}
}

func TestNormPath(t *testing.T) {
	for in, want := range map[string]string{
		"vlans/40":  "/vlans/40",
		"/vlans/40": "/vlans/40",
		" system ":  "/system",
		"/system":   "/system",
	} {
		if got := normPath(in); got != want {
			t.Errorf("normPath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParentCollection(t *testing.T) {
	for in, want := range map[string]string{
		"/vlans-ports/58-41":               "/vlans-ports",
		"/vlans/58":                        "/vlans",
		"/vlans/81/ipaddresses/IAAM-1.2.3": "/vlans/81/ipaddresses",
		"/stp":                             "",
		"/system":                          "",
	} {
		if got := parentCollection(in); got != want {
			t.Errorf("parentCollection(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCompactJSON(t *testing.T) {
	out, err := compactJSON([]byte("{\n \"b\": 2,\n \"a\": 1\n}"))
	if err != nil {
		t.Fatal(err)
	}
	// json.Marshal of a map sorts keys; whitespace is removed.
	if out != `{"a":1,"b":2}` {
		t.Fatalf("compactJSON = %q", out)
	}
}
