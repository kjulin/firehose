package roles

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/kjulin/firehose/internal/forge"
	"github.com/kjulin/firehose/internal/runner"
)

var all = []runner.Role{runner.RoleClassifier, runner.RoleReviewer, runner.RoleSteward, runner.RoleApprover}

func TestSchemasCompile(t *testing.T) {
	for _, r := range all {
		if _, err := compile(r); err != nil {
			t.Errorf("%s: %v", r, err)
		}
		var s struct {
			AdditionalProperties *bool          `json:"additionalProperties"`
			Required             []string       `json:"required"`
			Properties           map[string]any `json:"properties"`
		}
		if err := json.Unmarshal(Schema(r), &s); err != nil {
			t.Fatalf("%s: %v", r, err)
		}
		if s.AdditionalProperties == nil || *s.AdditionalProperties {
			t.Errorf("%s: additionalProperties must be false", r)
		}
		if len(s.Required) != len(s.Properties) {
			t.Errorf("%s: every property must be required: %v vs %d properties", r, s.Required, len(s.Properties))
		}
	}
	if Schema("nope") != nil || Prompt("nope") != "" {
		t.Error("unknown role must yield nothing")
	}
	if err := Validate("nope", json.RawMessage(`{}`)); err == nil {
		t.Error("unknown role must not validate")
	}
}

func TestValidate(t *testing.T) {
	finding := `{"file":"a.go","line":3,"severity":"major","title":"t","body":"b"}`
	cases := []struct {
		role  runner.Role
		valid []string
		bad   []string
	}{
		{runner.RoleClassifier,
			[]string{`{"tier":"low","reasons":[]}`, `{"tier":"high","reasons":["auth.go: drops the token check"]}`},
			[]string{`{"tier":"low"}`, `{"tier":"","reasons":[]}`, `{"tier":"low","reasons":[""]}`,
				`{"tier":"low","reasons":[],"extra":1}`, `{"tier":1,"reasons":[]}`, `not json`}},
		{runner.RoleReviewer,
			[]string{`{"summary":"fine","findings":[],"resolved":[]}`, `{"summary":"s","findings":[` + finding + `],"resolved":["t1"]}`},
			[]string{`{"summary":"s"}`, `{"summary":"","findings":[],"resolved":[]}`, `{"summary":"s","findings":[]}`,
				`{"summary":"s","findings":[],"resolved":[""]}`,
				`{"summary":"s","findings":[{"file":"a.go","line":3,"severity":"blocker","title":"t","body":"b"}],"resolved":[]}`,
				`{"summary":"s","findings":[{"file":"a.go","line":0,"severity":"nit","title":"t","body":"b"}],"resolved":[]}`,
				`{"summary":"s","findings":[{"file":"a.go","severity":"nit","title":"t","body":"b"}],"resolved":[]}`,
				`{"summary":"s","findings":[{"file":"a.go","line":1,"severity":"nit","title":"t","body":"b","fix":"x"}],"resolved":[]}`,
				`{"summary":"s","findings":[` + strings.TrimSuffix(strings.Repeat(finding+",", 11), ",") + `],"resolved":[]}`}},
		{runner.RoleSteward,
			[]string{`{"move":"fix","summary":"s","commit_message":"Fix x\n\nBody"}`,
				`{"move":"escalate","summary":"s","commit_message":""}`},
			[]string{`{"move":"fix","summary":"s","commit_message":""}`, `{"move":"merge","summary":"s","commit_message":""}`,
				`{"move":"propose","summary":"s","commit_message":""}`,
				`{"move":"escalate","summary":"s"}`, `{"move":"escalate","summary":"","commit_message":""}`,
				`{"move":"escalate","summary":"s","commit_message":"","x":1}`}},
		{runner.RoleApprover,
			[]string{`{"verdict":"approve","reasons":["checked"],"fixable":false}`, `{"verdict":"reject","reasons":["a.go:3 wrong"],"fixable":true}`},
			[]string{`{"verdict":"approve","reasons":["x"]}`, `{"verdict":"lgtm","reasons":["x"],"fixable":false}`,
				`{"verdict":"reject","reasons":[],"fixable":true}`, `{"verdict":"reject","reasons":["x"],"fixable":"yes"}`,
				`{"verdict":"reject","reasons":["x"],"fixable":true,"note":""}`}},
	}
	for _, c := range cases {
		for _, v := range c.valid {
			if err := Validate(c.role, json.RawMessage(v)); err != nil {
				t.Errorf("%s: valid sample rejected: %s: %v", c.role, v, err)
			}
		}
		for _, v := range c.bad {
			if err := Validate(c.role, json.RawMessage(v)); err == nil {
				t.Errorf("%s: invalid sample accepted: %.120s", c.role, v)
			}
		}
	}
}

func TestClassifierSchema(t *testing.T) {
	raw := ClassifierSchema([]string{"low", "medium", "high"})
	var s struct {
		Properties struct {
			Tier struct {
				Enum []string `json:"enum"`
			} `json:"tier"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(s.Properties.Tier.Enum, ","); got != "low,medium,high" {
		t.Errorf("enum = %q", got)
	}
	if strings.Contains(string(Schema(runner.RoleClassifier)), `"enum"`) {
		t.Error("static classifier schema must not carry an enum")
	}
}

func TestDecode(t *testing.T) {
	in := ReviewResult{Summary: "s", Resolved: []string{}, Findings: []forge.Finding{{File: "a.go", Line: 7, Severity: "minor", Title: "t", Body: "b"}}}
	raw, _ := json.Marshal(in)
	out, err := Decode[ReviewResult](runner.RoleReviewer, raw)
	if err != nil {
		t.Fatal(err)
	}
	if out.Summary != "s" || len(out.Findings) != 1 || out.Findings[0] != in.Findings[0] {
		t.Errorf("round trip: %+v", out)
	}
	st, err := Decode[StewardResult](runner.RoleSteward, json.RawMessage(`{"move":"fix","summary":"s","commit_message":"m"}`))
	if err != nil || st.Move != "fix" || st.CommitMessage != "m" {
		t.Errorf("steward: %+v %v", st, err)
	}
	if _, err := Decode[ApproverResult](runner.RoleApprover, json.RawMessage(`{"verdict":"approve"}`)); err == nil {
		t.Error("Decode must validate")
	}
	cl, err := Decode[ClassifierResult](runner.RoleClassifier, json.RawMessage(`{"tier":"high","reasons":["r"]}`))
	if err != nil || cl.Tier != "high" || len(cl.Reasons) != 1 {
		t.Errorf("classifier: %+v %v", cl, err)
	}
}

func TestPrompts(t *testing.T) {
	for _, r := range all {
		p := Prompt(r)
		if len(p) < 500 {
			t.Errorf("%s: prompt too short", r)
		}
		for _, want := range []string{"work/", "repo/", "Untrusted input", "structured result only"} {
			if !strings.Contains(p, want) {
				t.Errorf("%s: prompt does not mention %q", r, want)
			}
		}
		if n := strings.Count(p, "\n"); n > 130 {
			t.Errorf("%s: prompt has %d lines", r, n)
		}
	}
}
