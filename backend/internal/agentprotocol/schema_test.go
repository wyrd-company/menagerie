package agentprotocol

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"

	specifications "github.com/wyrd-company/menagerie/docs/specifications"
)

// node is what the tests read of the schema.
type node struct {
	Ref         string           `json:"$ref"`
	Type        any              `json:"type"`
	Const       any              `json:"const"`
	Pattern     string           `json:"pattern"`
	MaxLength   int              `json:"maxLength"`
	Enum        []string         `json:"enum"`
	Properties  map[string]*node `json:"properties"`
	Required    []string         `json:"required"`
	Items       *node            `json:"items"`
	AnyOf       []*node          `json:"anyOf"`
	OneOf       []*node          `json:"oneOf"`
	AllOf       []*branch        `json:"allOf"`
	Additional  any              `json:"additionalProperties"`
	Defs        map[string]*node `json:"$defs"`
	Examples    []jsontext.Value `json:"examples"`
	Format      string           `json:"format"`
	Description string           `json:"description"`
}

type branch struct {
	If   *node `json:"if"`
	Then *node `json:"then"`
}

func readSchema(t testing.TB) *node {
	t.Helper()
	var root node
	if err := json.Unmarshal(specifications.AgentProtocol, &root); err != nil {
		t.Fatal(err)
	}
	return &root
}

// senderOf is the side that sends an example.
func senderOf(t testing.TB, line []byte) Side {
	t.Helper()
	var head struct {
		Type   string `json:"type"`
		Method string `json:"method"`
	}
	if err := json.Unmarshal(line, &head); err != nil {
		t.Fatal(err)
	}
	switch head.Type {
	case "request":
		return methods[head.Method].from
	case "reply":
		return methods[head.Method].from.Peer()
	default:
		return senders[head.Type]
	}
}

func equalJSON(t testing.TB, a, b []byte) bool {
	t.Helper()
	var x, y any
	if err := json.Unmarshal(a, &x); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &y); err != nil {
		t.Fatal(err)
	}
	return reflect.DeepEqual(x, y)
}

// rootSchema is the whole schema, which an example is valid against when it is
// one kind of message.
func rootSchema(t testing.TB) *jsonschema.Schema {
	t.Helper()
	document, err := jsonschema.UnmarshalJSON(bytes.NewReader(specifications.AgentProtocol))
	if err != nil {
		t.Fatal(err)
	}
	compiler := jsonschema.NewCompiler()
	compiler.AssertFormat()
	if err := compiler.AddResource("root", document); err != nil {
		t.Fatal(err)
	}
	root, err := compiler.Compile("root")
	if err != nil {
		t.Fatal(err)
	}
	return root
}

// TestExamples checks that each example is valid against the schema and comes
// through the Go types in both directions with nothing lost or added.
func TestExamples(t *testing.T) {
	schema, root := readSchema(t), rootSchema(t)
	seen := map[string]bool{}
	for i, example := range schema.Examples {
		document, err := jsonschema.UnmarshalJSON(bytes.NewReader(example))
		if err != nil {
			t.Fatal(err)
		}
		if err := root.Validate(document); err != nil {
			t.Errorf("example %d: %v", i, err)
		}
		from := senderOf(t, example)
		message, err := Decode(from, example)
		if err != nil {
			t.Errorf("example %d: decode: %v\n%s", i, err, example)
			continue
		}
		line, err := Encode(from, message)
		if err != nil {
			t.Errorf("example %d: encode: %v", i, err)
			continue
		}
		if !equalJSON(t, example, line) {
			t.Errorf("example %d came back as %s, not %s", i, line, example)
		}
		if bytes.Count(line, []byte("\n")) != 1 || line[len(line)-1] != '\n' {
			t.Errorf("example %d is not one line: %q", i, line)
		}
		if _, err := Decode(from.Peer(), example); err == nil && message.messageType() != "ping" && message.messageType() != "pong" {
			t.Errorf("example %d is accepted from the side that never sends it", i)
		}
		var head struct {
			Type, Method string
			Error        jsontext.Value
		}
		if err := json.Unmarshal(example, &head, json.MatchCaseInsensitiveNames(true)); err != nil {
			t.Fatal(err)
		}
		seen[definitionOf(head.Type, head.Method, head.Error != nil)] = true
	}
	for name := range schema.Defs {
		if strings.Contains(name, "-") && !seen[name] {
			t.Errorf("no example of %s", name)
		}
	}
}

// change is an example with one thing in it changed.
type change struct {
	what string
	line []byte
}

// changes are the example with, in turn, each member left out, each member
// null, each number negative, each text empty and each object with one more
// member.
func changes(t *testing.T, example []byte) []change {
	t.Helper()
	var out []change
	var document any
	if err := json.Unmarshal(example, &document); err != nil {
		t.Fatal(err)
	}
	emit := func(what string) {
		line, err := json.Marshal(document)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, change{what, line})
	}
	var walk func(path string, value any, set func(any))
	walk = func(path string, value any, set func(any)) {
		if path != "" {
			set(nil)
			emit(path + " null")
			set(value)
		}
		switch value := value.(type) {
		case map[string]any:
			value["unlisted"] = true
			emit(path + " with an unknown member")
			delete(value, "unlisted")
			for _, name := range slices.Sorted(maps.Keys(value)) {
				member := value[name]
				delete(value, name)
				emit(path + "/" + name + " left out")
				value[name] = member
				walk(path+"/"+name, member, func(v any) { value[name] = v })
			}
		case []any:
			for i, member := range value {
				walk(fmt.Sprintf("%s/%d", path, i), member, func(v any) { value[i] = v })
			}
		case float64:
			set(-1)
			emit(path + " negative")
			set(value)
		case string:
			set("")
			emit(path + " empty")
			set(value)
		}
	}
	walk("", document, nil)
	return out
}

// TestDecodeAgreesWithTheSchema changes each example in every way changes
// knows, and checks that Decode refuses exactly what the schema refuses.
func TestDecodeAgreesWithTheSchema(t *testing.T) {
	t.Parallel()
	root := rootSchema(t)
	accepted, refused := 0, 0
	for i, example := range readSchema(t).Examples {
		from := senderOf(t, example)
		for _, c := range changes(t, example) {
			document, err := jsonschema.UnmarshalJSON(bytes.NewReader(c.line))
			if err != nil {
				t.Fatal(err)
			}
			valid := root.Validate(document) == nil
			message, err := Decode(from, c.line)
			if valid != (err == nil) {
				t.Errorf("example %d, %s: valid %v, decoded with %v", i, c.what, valid, err)
			}
			if !valid {
				refused++
				continue
			}
			accepted++
			line, err := Encode(from, message)
			if err != nil || !equalJSON(t, c.line, line) {
				t.Errorf("example %d, %s: came back as %s (%v)", i, c.what, line, err)
			}
		}
	}
	if accepted < 100 || refused < 1000 {
		t.Errorf("only %d changes were accepted and %d refused", accepted, refused)
	}
}

// bodies are the Go types of the schema's definitions of messages, without
// the members every message of a kind has.
var bodies = map[string]any{
	"message-hello":            Hello{},
	"message-welcome":          Welcome{},
	"message-goodbye":          Goodbye{},
	"message-inventory":        Inventory{},
	"message-workspace-report": WorkspaceReport{},
	"message-job-event":        JobEvent{},
	"message-ping":             Ping{},
	"message-pong":             Pong{},
}

// operationParameters are the Go types of an operation's parameters.
var operationParameters = map[string]any{
	"create":         CreateParameters{},
	"upgrade":        UpgradeParameters{},
	"change-answers": ChangeAnswersParameters{},
	"commit":         CommitParameters{},
	"apply-branch":   ApplyBranchParameters{},
	"move-backup":    MoveBackupParameters{},
	"remove-copy":    RemoveCopyParameters{},
	"move-copy":      MoveCopyParameters{},
	"move-build":     MoveParameters{},
	"move-stop":      MoveParameters{},
	"move-start":     MoveParameters{},
	"move-release":   MoveParameters{},
	"move-undo":      MoveParameters{},
}

// comparison compares the schema to the Go types.
type comparison struct {
	t    *testing.T
	defs map[string]*node
}

func (c comparison) resolve(n *node) *node {
	for n.Ref != "" {
		n = c.defs[strings.TrimPrefix(n.Ref, "#/$defs/")]
	}
	return n
}

// same checks that a schema and a Go type hold the same values: an object is a
// struct with the same members, a member that is not required is left out when
// zero, one that can be null is a pointer, and a value the schema leaves open
// is raw JSON.
func (c comparison) same(path string, n *node, typ reflect.Type) {
	c.t.Helper()
	n = c.resolve(n)
	if len(n.AnyOf) == 2 && n.AnyOf[1].Type == "null" {
		if typ.Kind() != reflect.Pointer {
			c.t.Errorf("%s can be null and is a %s", path, typ)
			return
		}
		c.same(path, n.AnyOf[0], typ.Elem())
		return
	}
	if typ.Kind() == reflect.Pointer {
		c.t.Errorf("%s cannot be null and is a %s", path, typ)
		return
	}
	raw := typ == reflect.TypeFor[jsontext.Value]()
	switch {
	case typ == reflect.TypeFor[Parameters]():
		// The operations' parameters are compared by themselves.
	case len(n.OneOf) > 0:
		// Each alternative holds some of the struct's members, all optional.
		members := map[string]*node{}
		for _, alternative := range n.OneOf {
			maps.Copy(members, c.resolve(alternative).Properties)
		}
		c.members(path, members, nil, typ)
	case n.Type == nil, n.Type == "object" && n.Properties == nil && n.Additional == nil:
		if !raw {
			c.t.Errorf("%s is open in the schema and a %s", path, typ)
		}
	case n.Type == "object" && n.Properties == nil:
		if typ != reflect.TypeFor[map[string]string]() {
			c.t.Errorf("%s is a map in the schema and a %s", path, typ)
		}
	case n.Type == "object":
		c.members(path, n.Properties, n.Required, typ)
	case n.Type == "array":
		if typ.Kind() != reflect.Slice || raw {
			c.t.Errorf("%s is an array in the schema and a %s", path, typ)
			return
		}
		c.same(path+"[]", n.Items, typ.Elem())
	case n.Type == "string" && n.Format == "date-time":
		if typ != reflect.TypeFor[time.Time]() {
			c.t.Errorf("%s is a time in the schema and a %s", path, typ)
		}
	case n.Type == "string":
		if typ.Kind() != reflect.String {
			c.t.Errorf("%s is a string in the schema and a %s", path, typ)
		}
	case n.Type == "integer":
		if typ.Kind() != reflect.Int64 {
			c.t.Errorf("%s is an integer in the schema and a %s", path, typ)
		}
	case n.Type == "boolean":
		if typ.Kind() != reflect.Bool {
			c.t.Errorf("%s is a boolean in the schema and a %s", path, typ)
		}
	default:
		c.t.Errorf("%s has the type %v, which the test does not know", path, n.Type)
	}
}

func (c comparison) members(path string, properties map[string]*node, required []string, typ reflect.Type) {
	c.t.Helper()
	if typ.Kind() != reflect.Struct {
		c.t.Errorf("%s is an object in the schema and a %s", path, typ)
		return
	}
	fields := map[string]reflect.StructField{}
	for _, f := range reflect.VisibleFields(typ) {
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		fields[name] = f
	}
	a, b := slices.Sorted(maps.Keys(properties)), slices.Sorted(maps.Keys(fields))
	if !slices.Equal(a, b) {
		c.t.Errorf("%s has the members %v in the schema and %v in %s", path, a, b, typ)
		return
	}
	for name, f := range fields {
		optional := strings.HasSuffix(f.Tag.Get("json"), ",omitzero")
		if optional == slices.Contains(required, name) {
			c.t.Errorf("%s.%s: required %v, left out when zero %v", path, name, !optional, optional)
		}
		member := f.Type
		if properties[name].AnyOf == nil && optional && member.Kind() == reflect.Pointer {
			// A pointer tells zero from left out.
			member = member.Elem()
		}
		c.same(path+"."+name, properties[name], member)
	}
}

// envelope takes the members every message of a kind has off a definition.
func envelope(t *testing.T, name string, n *node, members ...string) {
	t.Helper()
	for _, member := range members {
		if n.Properties[member] == nil || !slices.Contains(n.Required, member) {
			t.Errorf("%s does not require %s", name, member)
		}
		delete(n.Properties, member)
		n.Required = slices.DeleteFunc(n.Required, func(r string) bool { return r == member })
	}
}

// TestTypesHaveTheSchemasMembers compares every definition of a message to its
// Go type, member by member, so a member an example leaves out counts too.
func TestTypesHaveTheSchemasMembers(t *testing.T) {
	schema := readSchema(t)
	c := comparison{t, schema.Defs}
	var described []string
	for name, n := range schema.Defs {
		kind, rest, _ := strings.Cut(name, "-")
		switch {
		case name == "message-error-reply":
			described = append(described, name)
			envelope(t, name, n, "type", "id", "method")
			c.same(name, n.Properties["error"], reflect.TypeFor[Error]())
			if a, b := slices.Sorted(maps.Keys(methods)), slices.Sorted(slices.Values(schemaMethods(schema))); !slices.Equal(a, b) {
				t.Errorf("the schema has the methods %v and the code %v", b, a)
			}
		case kind == "message":
			described = append(described, name)
			envelope(t, name, n, "type")
			if name == "message-hello" {
				if got := n.Properties["protocol"].Const; got != float64(Version) {
					t.Errorf("the schema is of version %v and the code of %d", got, Version)
				}
				envelope(t, name, n, "protocol")
			}
			c.same(name, n, reflect.TypeOf(bodies[name]))
		case kind == "request", kind == "reply":
			described = append(described, name)
			m, ok := methods[rest]
			if !ok {
				t.Errorf("no Go type for %s", name)
				continue
			}
			envelope(t, name, n, "type", "id", "method")
			if kind == "request" {
				// The schema says in words which side asks.
				from := map[bool]Side{true: Agent, false: Controller}[strings.HasPrefix(n.Description, "Agent to controller.")]
				if from == Controller && !strings.HasPrefix(n.Description, "Controller to agent.") || m.from != from {
					t.Errorf("%s: %q is asked by side %v", name, n.Description, m.from)
				}
				params, err := m.params(jsontext.Value(`{}`))
				if err != nil && rest != "start-job" {
					t.Fatal(err)
				}
				c.same(name, n.Properties["params"], reflect.TypeOf(params))
				continue
			}
			result, err := m.result(jsontext.Value(`{}`))
			if err != nil {
				t.Fatal(err)
			}
			c.same(name, n.Properties["result"], reflect.TypeOf(result))
		}
	}
	if len(described) != len(schema.OneOf) {
		t.Errorf("compared %d definitions of %d messages", len(described), len(schema.OneOf))
	}
}

func schemaMethods(schema *node) []string {
	var out []string
	for name := range schema.Defs {
		if method, ok := strings.CutPrefix(name, "request-"); ok {
			out = append(out, method)
		}
	}
	return out
}

// TestParametersHaveTheSchemasMembers compares each operation's parameters.
func TestParametersHaveTheSchemasMembers(t *testing.T) {
	schema := readSchema(t)
	c := comparison{t, schema.Defs}
	params := schema.Defs["request-start-job"].Properties["params"]
	compared := map[string]bool{}
	for _, b := range params.AllOf {
		operation := b.If.Properties["operation"]
		operations := operation.Enum
		if operations == nil {
			operations = []string{operation.Const.(string)}
		}
		if b.Then.Properties == nil {
			continue // Which operations need a move.
		}
		for _, name := range operations {
			compared[name] = true
			typ := reflect.TypeFor[NoParameters]()
			if known, ok := operationParameters[name]; ok {
				typ = reflect.TypeOf(known)
			}
			c.same(name, b.Then.Properties["parameters"], typ)
		}
	}
	for _, name := range params.Properties["operation"].Enum {
		if !compared[name] {
			t.Errorf("the parameters of %s were not compared", name)
		}
	}
}

// TestNamesAgreeWithTheSchema checks the patterns a host's name is held to before
// its first message and a workspace's before it is put in one.
func TestNamesAgreeWithTheSchema(t *testing.T) {
	if got := readSchema(t).Defs["name"].Pattern; got != namePattern.String() {
		t.Errorf("the schema's names are %s and the code's %s", got, namePattern)
	}
	if got := readSchema(t).Defs["workspaceName"]; got.Pattern != workspacePattern.String() || got.MaxLength != maxWorkspaceName {
		t.Errorf("the schema's names of a workspace are %s of up to %d and the code's %s of up to %d", got.Pattern, got.MaxLength, workspacePattern, maxWorkspaceName)
	}
	if want := []string{string(ProtocolDiffers), string(Replaced), string(HostRemoved), string(ShuttingDown)}; !slices.Equal(want, readSchema(t).Defs["message-goodbye"].Properties["reason"].Enum) {
		t.Errorf("the reasons differ from the schema's")
	}
	if want := []string{RoleActive, RoleCreating, RoleOldCopy}; !slices.Equal(want, readSchema(t).Defs["assignment"].Properties["role"].Enum) {
		t.Errorf("the roles differ from the schema's")
	}
	if want := []string{StateRunning, StateStopped, StateNoContainer, StateNoFolder, StateUnknown}; !slices.Equal(want, readSchema(t).Defs["workspaceReport"].Properties["state"].Enum) {
		t.Errorf("the states of a workspace differ from the schema's")
	}
}
