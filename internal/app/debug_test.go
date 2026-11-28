package app

import (
	"encoding/json"
	"testing"

	"github.com/tk103331/mymcp/internal/gateway"
)

func TestGroupDebugTools(t *testing.T) {
	tools := []gateway.ToolInfo{
		{Server: "alpha", Tool: "one"},
		{Server: "alpha", Tool: "two"},
		{Server: "beta", Tool: "three"},
	}
	groups := groupDebugTools(tools)
	if len(groups) != 2 {
		t.Fatalf("groups = %d, want 2", len(groups))
	}
	if groups[0].Server != "alpha" || len(groups[0].Tools) != 2 {
		t.Fatalf("first group = %+v", groups[0])
	}
	if groups[1].Server != "beta" || len(groups[1].Tools) != 1 {
		t.Fatalf("second group = %+v", groups[1])
	}
	if got := groupDebugTools(nil); len(got) != 0 {
		t.Fatalf("empty tools produced %d groups", len(got))
	}
}

func TestSchemaSkeleton(t *testing.T) {
	cases := []struct {
		name   string
		schema string
		want   string
	}{
		{"empty", `{}`, `{}`},
		{"none", ``, `{}`},
		{
			"typed placeholders",
			`{"properties":{"text":{"type":"string"},"count":{"type":"integer"},
			 "on":{"type":"boolean"},"tags":{"type":"array","items":{"type":"string"}}}}`,
			`{
  "count": 0,
  "on": false,
  "tags": [],
  "text": ""
}`,
		},
		{
			"default and enum first",
			`{"properties":{"mode":{"enum":["fast","slow"]},"retries":{"type":"integer","default":3}}}`,
			`{
  "mode": "fast",
  "retries": 3
}`,
		},
		{
			"nested objects and array items",
			`{"properties":{"filter":{"type":"object","properties":{"name":{"type":"string"},
			 "min":{"type":"number"}}},"rows":{"type":"array","items":{"type":"object",
			 "properties":{"id":{"type":"string"}}}}}}`,
			`{
  "filter": {
    "min": 0,
    "name": ""
  },
  "rows": [
    {
      "id": ""
    }
  ]
}`,
		},
	}
	for _, testCase := range cases {
		got := schemaSkeleton(json.RawMessage(testCase.schema))
		if got != testCase.want {
			t.Fatalf("%s:\ngot  %s\nwant %s", testCase.name, got, testCase.want)
		}
	}
}
