package api

import (
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"gopkg.in/yaml.v3"

	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/devcontainer"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/store"
)

type openAPIDoc struct {
	Paths      map[string]map[string]any `yaml:"paths"`
	Components struct {
		Schemas map[string]struct {
			Enum       []string `yaml:"enum"`
			Properties map[string]struct {
				Enum     []string `yaml:"enum"`
				Examples []string `yaml:"examples"`
			} `yaml:"properties"`
		} `yaml:"schemas"`
	} `yaml:"components"`
}

func loadOpenAPI(t *testing.T) openAPIDoc {
	t.Helper()
	data, err := os.ReadFile("../../../docs/specifications/workspace-api.openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var doc openAPIDoc
	if err := yaml.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

func joinSorted(items []string) string {
	sort.Strings(items)
	return strings.Join(items, "\n")
}

func TestOpenAPIPathsAgreeWithRoutes(t *testing.T) {
	doc := loadOpenAPI(t)
	var documented []string
	for path, item := range doc.Paths {
		for method := range item {
			if method == "parameters" {
				continue
			}
			documented = append(documented, strings.ToUpper(method)+" "+path)
		}
	}
	var served []string
	for _, r := range New(Options{}).Routes() {
		served = append(served, r.Method+" "+r.Pattern)
	}
	if a, b := joinSorted(documented), joinSorted(served); a != b {
		t.Fatalf("documented:\n%s\n\nserved:\n%s", a, b)
	}
}

func TestOpenAPIEnumsAgreeWithCode(t *testing.T) {
	doc := loadOpenAPI(t)
	schemas := doc.Components.Schemas
	// The agent's packages serve the operations, and their own tests check it.
	ops := append(slices.Collect(maps.Keys(operations)), controller.OperationMove)
	if a, b := joinSorted(schemas["JobRequest"].Properties["operation"].Enum), joinSorted(ops); a != b {
		t.Errorf("operations documented %q served %q", a, b)
	}
	states := []string{string(jobs.Running), string(jobs.WaitingForAnswers), string(jobs.Succeeded), string(jobs.Failed), string(jobs.Ended)}
	if a, b := joinSorted(schemas["JobState"].Enum), joinSorted(states); a != b {
		t.Errorf("job states documented %q code %q", a, b)
	}
	if a, b := joinSorted(schemas["JobLimit"].Properties["scope"].Enum), joinSorted([]string{jobs.ScopeJob, jobs.ScopePhase}); a != b {
		t.Errorf("limit scopes documented %q code %q", a, b)
	}
	for _, kind := range []string{jobs.KindTimedOut, controller.KindAgentRestarted} {
		if !slices.Contains(schemas["JobError"].Properties["kind"].Examples, kind) {
			t.Errorf("error kind %s undocumented", kind)
		}
	}
	containers := []string{devcontainer.StateRunning, devcontainer.StateStopped, devcontainer.StateNoContainer, store.StateNoFolder}
	if a, b := joinSorted(schemas["Workspace"].Properties["state"].Enum), joinSorted(containers); a != b {
		t.Errorf("workspace states documented %q code %q", a, b)
	}
}

// TestOpenAPIJobAgreesWithTheSnapshot checks that the documented job has
// exactly the members a snapshot encodes.
func TestOpenAPIJobAgreesWithTheSnapshot(t *testing.T) {
	doc := loadOpenAPI(t)
	var documented, encoded []string
	for name := range doc.Components.Schemas["Job"].Properties {
		documented = append(documented, name)
	}
	raw, err := json.Marshal(jobs.Snapshot{})
	if err != nil {
		t.Fatal(err)
	}
	var members map[string]any
	if err := json.Unmarshal(raw, &members); err != nil {
		t.Fatal(err)
	}
	for name := range members {
		encoded = append(encoded, name)
	}
	if a, b := joinSorted(documented), joinSorted(encoded); a != b {
		t.Errorf("job documented:\n%s\n\nencoded:\n%s", a, b)
	}
}

// validateOpenAPIResponse checks the body of a real handler against its documented schema.
func validateOpenAPIResponse(t *testing.T, route string, body []byte) {
	t.Helper()
	validateOpenAPIAnswer(t, "get", route, 200, body)
}

// validateOpenAPIAnswer is validateOpenAPIResponse for any method and status.
func validateOpenAPIAnswer(t *testing.T, method, route string, status int, body []byte) {
	t.Helper()
	data, err := os.ReadFile("../../../docs/specifications/workspace-api.openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]any
	if err := yaml.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	compiler := jsonschema.NewCompiler()
	compiler.AssertFormat()
	if err := compiler.AddResource("openapi", document); err != nil {
		t.Fatal(err)
	}
	schema, err := compiler.Compile("openapi#/paths/" + strings.ReplaceAll(route, "/", "~1") + "/" + method + "/responses/" + strconv.Itoa(status) + "/content/application~1json/schema")
	if err != nil {
		t.Fatal(err)
	}
	instance, err := jsonschema.UnmarshalJSON(bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if err := schema.Validate(instance); err != nil {
		t.Fatalf("%s body violates OpenAPI: %v", route, err)
	}
}
