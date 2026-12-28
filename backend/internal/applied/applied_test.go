package applied

import "testing"

func TestParseLineTwo(t *testing.T) {
	data := []byte(`{
		"$schema": "https://wyrd.foo/toha/schemas/applied-record/2",
		"applications": [
			{
				"target": "nested",
				"template": "gh:example-org/nested@v1.0.0",
				"source": "gh:example-org/nested",
				"commit": "a100000000000000000000000000000000000000"
			},
			{
				"target": ".",
				"template": "gh:example-org/kit@v1.2.0#templates/kit",
				"source": "gh:example-org/kit#templates/kit",
				"commit": "c120000000000000000000000000000000000000",
				"generated": "2026-12-21T10:00:00+00:00[UTC]",
				"parts": [],
				"answers": {"label": "sample"},
				"context": {},
				"paths": {},
				"template_version": "2.0.0",
				"render_inputs": {"projection": 2, "previous": {"answers": {"label": "sample"}}}
			}
		]
	}`)
	got, err := Parse(data)
	want := Record{Source: "gh:example-org/kit#templates/kit", Ref: "v1.2.0", Commit: "c120000000000000000000000000000000000000"}
	if err != nil || got != want {
		t.Fatalf("Parse(line 2) = %+v, %v, want %+v", got, err, want)
	}
}
