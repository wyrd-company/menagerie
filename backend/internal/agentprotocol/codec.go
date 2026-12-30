// ---
// relationships:
//   implements: agent-protocol
//   references: controller-and-agents
// ---

// Package agentprotocol is the messages an agent and the controller exchange:
// their Go types, and the lines they travel as. A message is checked against
// the types and against the published schema in both directions, so a sender
// learns of a message that would end the session before it sends it. No error
// holds a value of a message, because a message can hold a secret.
package agentprotocol

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/santhosh-tekuri/jsonschema/v6"

	specifications "github.com/wyrd-company/menagerie/docs/specifications"
)

// Version is the protocol's version. Any change to a message changes it.
const Version = 2

// Subsystem is the SSH subsystem that carries the messages.
const Subsystem = "menagerie-agent"

// MaxLine is the most bytes a message can have, without the line's end.
const MaxLine = 64 << 20

// MaxValue is the most bytes an opaque value can have so that the message that
// carries it, an event of a job or a reply, has no more than MaxLine.
const MaxValue = MaxLine - 64<<10

// ErrTooLarge means a message has more than MaxLine bytes.
var ErrTooLarge = errors.New("the message is larger than 64 MiB")

// InvalidError says where a message breaks the protocol and how. It holds no
// value of the message.
type InvalidError struct {
	// Path is the JSON pointer of what is wrong, "" for the whole message.
	Path string
	// Problem names the rule it breaks.
	Problem string
}

func (e *InvalidError) Error() string {
	if e.Path == "" {
		return "invalid message: " + e.Problem
	}
	// The path can end in a name the sender chose.
	return fmt.Sprintf("invalid message: %s at %.200q", e.Problem, e.Path)
}

// Side is one of the two ends of a session.
type Side int

// The sides.
const (
	Agent Side = iota
	Controller
)

// Peer is the other side.
func (s Side) Peer() Side { return Controller - s }

// senders names, for each type of message that only one side sends, that side.
var senders = map[string]Side{
	"hello":            Agent,
	"inventory":        Agent,
	"workspace-report": Agent,
	"job-event":        Agent,
	"welcome":          Controller,
	"goodbye":          Controller,
}

// method is what the codec knows of one method: who asks, and how to decode
// what its request and its reply hold.
type method struct {
	from   Side
	params func(jsontext.Value) (Params, error)
	result func(jsontext.Value) (Result, error)
}

func answered[P ParamsFor[R], R Result](from Side) method {
	return method{
		from:   from,
		params: func(raw jsontext.Value) (Params, error) { return decodeAs[P](raw) },
		result: func(raw jsontext.Value) (Result, error) { return decodeAs[R](raw) },
	}
}

var methods = map[string]method{
	"start-job":                answered[StartJob](Controller),
	"job-events":               answered[JobEvents](Controller),
	"answer-job":               answered[AnswerJob](Controller),
	"cancel-job":               answered[CancelJob](Controller),
	"assign":                   answered[Assign](Controller),
	"pairing-token":            answered[PairingToken](Controller),
	"policies":                 answered[Policies](Controller),
	"credentials":              answered[Credentials](Controller),
	"read-template-address":    answered[ReadTemplateAddress](Controller),
	"check-template":           answered[CheckTemplate](Controller),
	"check-backup-repository":  answered[CheckBackupRepository](Controller),
	"plan-move":                answered[PlanMove](Controller),
	"record-backup-repository": answered[RecordBackupRepository](Agent),
	"take-over":                answered[TakeOver](Agent),
}

// decodeAs decodes strictly: names match with their case, and an unknown or a
// repeated member and text that is not UTF-8 are errors.
func decodeAs[T any](raw []byte) (T, error) {
	var v T
	err := json.Unmarshal(raw, &v, json.RejectUnknownMembers(true))
	return v, describe(err)
}

// describe turns an error of the JSON packages into one without a value.
func describe(err error) error {
	var semantic *json.SemanticError
	var syntactic *jsontext.SyntacticError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &syntactic):
		if errors.Is(err, jsontext.ErrDuplicateName) {
			return &InvalidError{string(syntactic.JSONPointer), "a repeated member"}
		}
		return &InvalidError{string(syntactic.JSONPointer), "not JSON in UTF-8"}
	case errors.As(err, &semantic) && errors.Is(err, json.ErrUnknownName):
		return &InvalidError{string(semantic.JSONPointer), "an unknown member"}
	case errors.As(err, &semantic):
		return &InvalidError{string(semantic.JSONPointer), "a value of another type"}
	default:
		return &InvalidError{"", "not a message"}
	}
}

// definitions are the schema's definitions of the messages, by name. The
// schema is part of the program, so one that does not compile is a mistake in
// the program.
var definitions = sync.OnceValue(func() map[string]*jsonschema.Schema {
	const address = "agent-protocol"
	document, err := jsonschema.UnmarshalJSON(bytes.NewReader(specifications.AgentProtocol))
	if err != nil {
		panic(fmt.Sprintf("agent protocol schema: %v", err))
	}
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource(address, document); err != nil {
		panic(fmt.Sprintf("agent protocol schema: %v", err))
	}
	out := map[string]*jsonschema.Schema{}
	for name := range document.(map[string]any)["$defs"].(map[string]any) {
		out[name] = compiler.MustCompile(address + "#/$defs/" + name)
	}
	return out
})

// check holds one line to the schema's definition of its message.
func check(definition string, line []byte) error {
	schema, ok := definitions()[definition]
	if !ok {
		return &InvalidError{"", "no definition of a " + definition}
	}
	document, err := jsonschema.UnmarshalJSON(bytes.NewReader(line))
	if err != nil {
		return &InvalidError{"", "not JSON in UTF-8"}
	}
	err = schema.Validate(document)
	var invalid *jsonschema.ValidationError
	if !errors.As(err, &invalid) {
		return err
	}
	for len(invalid.Causes) > 0 {
		invalid = invalid.Causes[0]
	}
	path := ""
	for _, member := range invalid.InstanceLocation {
		path += "/" + strings.NewReplacer("~", "~0", "/", "~1").Replace(member)
	}
	return &InvalidError{path, "a value the definition's " + strings.Join(invalid.ErrorKind.KeywordPath(), "/") + " refuses"}
}

// typed adds the type to a message of one struct.
type typed[M any] struct {
	Type string `json:"type"`
	Body M      `json:",embed"`
}

type helloLine struct {
	Type     string `json:"type"`
	Protocol int    `json:"protocol"`
	Body     Hello  `json:",embed"`
}

type requestLine struct {
	Type   string         `json:"type"`
	ID     string         `json:"id"`
	Method string         `json:"method"`
	Params jsontext.Value `json:"params"`
}

type replyLine struct {
	Type   string         `json:"type"`
	ID     string         `json:"id"`
	Method string         `json:"method"`
	Result jsontext.Value `json:"result,omitzero"`
	Error  *Error         `json:"error,omitzero"`
}

// definitionOf names the schema's definition of a message, which its type, a
// request's method and whether a reply has an error decide.
func definitionOf(messageType, method string, failed bool) string {
	switch {
	case messageType == "reply" && failed:
		return "message-error-reply"
	case messageType == "request", messageType == "reply":
		return messageType + "-" + method
	default:
		return "message-" + messageType
	}
}

// Decode reads one line that side from sent, without its end.
func Decode(from Side, line []byte) (Message, error) {
	var head struct {
		Type   string         `json:"type"`
		Method string         `json:"method"`
		Error  jsontext.Value `json:"error"`
	}
	if err := describe(json.Unmarshal(line, &head)); err != nil {
		return nil, err
	}
	if only, ok := senders[head.Type]; ok && only != from {
		return nil, &InvalidError{"/type", "a type the other side sends"}
	}
	message, err := decode(from, head.Type, head.Method, line)
	if err != nil {
		return nil, err
	}
	if err := check(definitionOf(head.Type, head.Method, head.Error != nil), line); err != nil {
		return nil, err
	}
	return message, nil
}

func decode(from Side, messageType, methodName string, line []byte) (Message, error) {
	switch messageType {
	case "hello":
		m, err := decodeAs[helloLine](line)
		return m.Body, err
	case "welcome":
		return decodeTyped[Welcome](line)
	case "goodbye":
		return decodeTyped[Goodbye](line)
	case "inventory":
		return decodeTyped[Inventory](line)
	case "workspace-report":
		return decodeTyped[WorkspaceReport](line)
	case "job-event":
		return decodeTyped[JobEvent](line)
	case "ping":
		return decodeTyped[Ping](line)
	case "pong":
		return decodeTyped[Pong](line)
	case "request", "reply":
	default:
		return nil, &InvalidError{"/type", "an unknown type"}
	}
	known, ok := methods[methodName]
	if !ok {
		return nil, &InvalidError{"/method", "an unknown method"}
	}
	if messageType == "request" {
		if known.from != from {
			return nil, &InvalidError{"/method", "a method the other side asks for"}
		}
		m, err := decodeAs[requestLine](line)
		if err != nil {
			return nil, err
		}
		params, err := known.params(m.Params)
		return Request{ID: m.ID, Params: params}, within("/params", err)
	}
	if known.from == from {
		return nil, &InvalidError{"/method", "a method the other side answers"}
	}
	m, err := decodeAs[replyLine](line)
	if err != nil {
		return nil, err
	}
	if m.Error != nil {
		return Reply{ID: m.ID, Method: m.Method, Error: m.Error}, nil
	}
	result, err := known.result(m.Result)
	return Reply{ID: m.ID, Method: m.Method, Result: result}, within("/result", err)
}

func decodeTyped[M Message](line []byte) (Message, error) {
	m, err := decodeAs[typed[M]](line)
	return m.Body, err
}

// within puts a member's path before that of an error inside it.
func within(path string, err error) error {
	var invalid *InvalidError
	if errors.As(err, &invalid) {
		return &InvalidError{path + invalid.Path, invalid.Problem}
	}
	return err
}

// Encode writes a message that side from sends as one line, with its end. A
// nil slice or map is written empty. A message with more than MaxLine bytes
// fails with ErrTooLarge.
func Encode(from Side, m Message) ([]byte, error) {
	var line any
	methodName, failed := "", false
	switch m := m.(type) {
	case Hello:
		line = helloLine{m.messageType(), Version, m}
	case Welcome:
		line = typed[Welcome]{m.messageType(), m}
	case Goodbye:
		line = typed[Goodbye]{m.messageType(), m}
	case Inventory:
		line = typed[Inventory]{m.messageType(), m}
	case WorkspaceReport:
		line = typed[WorkspaceReport]{m.messageType(), m}
	case JobEvent:
		line = typed[JobEvent]{m.messageType(), m}
	case Ping:
		line = typed[Ping]{m.messageType(), m}
	case Pong:
		line = typed[Pong]{m.messageType(), m}
	case Request:
		methodName = m.Params.Method()
		if methods[methodName].from != from {
			return nil, &InvalidError{"/method", "a method the other side asks for"}
		}
		params, err := marshal(m.Params)
		if err != nil {
			return nil, within("/params", err)
		}
		line = requestLine{m.messageType(), m.ID, methodName, params}
	case Reply:
		methodName, failed = m.Method, m.Error != nil
		if methods[methodName].from == from {
			return nil, &InvalidError{"/method", "a method the other side answers"}
		}
		reply := replyLine{Type: m.messageType(), ID: m.ID, Method: methodName, Error: m.Error}
		if !failed {
			result, err := marshal(m.Result)
			if err != nil {
				return nil, within("/result", err)
			}
			reply.Result = result
		}
		line = reply
	}
	if only, ok := senders[m.messageType()]; ok && only != from {
		return nil, &InvalidError{"/type", "a type the other side sends"}
	}
	raw, err := marshal(line)
	if err != nil {
		return nil, err
	}
	if len(raw) > MaxLine {
		return nil, ErrTooLarge
	}
	if err := check(definitionOf(m.messageType(), methodName, failed), raw); err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

// marshal writes v on one line. Opaque values keep their text but for the
// space between their tokens.
func marshal(v any) ([]byte, error) {
	raw, err := json.Marshal(v, jsontext.PreserveRawStrings(true))
	return raw, describe(err)
}

// HelloVersion reads the protocol version of an agent's first line. A hello
// keeps its type and protocol members in every version, so nothing else is
// looked at.
func HelloVersion(line []byte) (int, error) {
	var head struct {
		Type     string `json:"type"`
		Protocol *int   `json:"protocol"`
	}
	if err := describe(json.Unmarshal(line, &head)); err != nil {
		return 0, err
	}
	if head.Type != "hello" {
		return 0, &InvalidError{"/type", "a first message that is no hello"}
	}
	if head.Protocol == nil {
		return 0, &InvalidError{"", "a hello without a protocol version"}
	}
	return *head.Protocol, nil
}

// ReadLine reads one line without its end. It fails with ErrTooLarge as soon
// as the line has more than MaxLine bytes, and with io.ErrUnexpectedEOF when
// the stream ends inside a line.
func ReadLine(r *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		part, err := r.ReadSlice('\n')
		whole := err == nil
		if whole {
			part = part[:len(part)-1]
		}
		if len(line)+len(part) > MaxLine {
			return nil, ErrTooLarge
		}
		line = append(line, part...)
		switch {
		case whole:
			return line, nil
		case errors.Is(err, bufio.ErrBufferFull):
		case errors.Is(err, io.EOF) && len(line) > 0:
			return nil, io.ErrUnexpectedEOF
		default:
			return nil, err
		}
	}
}

// namePattern is the form of a host's name.
var namePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// ValidName reports whether name can be a host's name.
func ValidName(name string) bool { return namePattern.MatchString(name) }

// workspacePattern is the form of a workspace's name.
var workspacePattern = regexp.MustCompile(`^[^./\x00][^/\x00]*$`)

// maxWorkspaceName is the most characters a workspace's name can have.
const maxWorkspaceName = 255

// ValidWorkspaceName reports whether a message can name the workspace. A folder
// whose name is no text in UTF-8 is a workspace that none can.
func ValidWorkspaceName(name string) bool {
	return utf8.ValidString(name) && utf8.RuneCountInString(name) <= maxWorkspaceName && workspacePattern.MatchString(name)
}

// NewID returns an identifier no other sender chose.
func NewID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
