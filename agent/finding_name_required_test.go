package agent

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// A finding recorded with an empty name renders as a blank row in the list and in
// every report that quotes it, and nothing downstream can reconstruct a title that
// was never sent. The tool rejects it at the boundary, before any task context is
// needed, so the model supplies a name while the evidence is still in front of it.
func TestReportFindingRejectsAnEmptyName(t *testing.T) {
	ts := NewToolSet(nil, "")
	cases := map[string]string{
		"omitted": `{"vulnclass":"xss","severity":"high","summary":"reflected payload","evidence":"<script>"}`,
		"empty":   `{"vulnclass":"xss","name":"","severity":"high","summary":"reflected payload","evidence":"<script>"}`,
		"blank":   `{"vulnclass":"xss","name":"   ","severity":"high","summary":"reflected payload","evidence":"<script>"}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			res, err := ts.addFinding().Call(context.Background(), json.RawMessage(body), nil)
			if err != nil {
				t.Fatalf("call returned a transport error: %v", err)
			}
			if !res.IsError {
				t.Fatalf("finding with no name was accepted: %q", res.Flatten())
			}
			if got := res.Flatten(); !strings.Contains(got, "name is required") {
				t.Fatalf("error does not ask for a name: %q", got)
			}
		})
	}
}

// The schema must advertise name as required too: a validation error alone teaches
// the model only after a wasted round trip.
func TestReportFindingSchemaRequiresName(t *testing.T) {
	schema := NewToolSet(nil, "").addFinding().InputSchema()
	required, _ := schema["required"].([]string)
	if !slices.Contains(required, "name") {
		t.Fatalf("name missing from the required list: %#v", schema["required"])
	}
}
