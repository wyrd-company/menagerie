package agentprotocol

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

const testID = "0000000000000000000000000000000a"

// ofJob are the members of a job-event that say whose job it is, as text.
const ofJob = `"workspace":"sample","operation":"rebuild",`

// jobEvent is an event of the job testID.
func jobEvent(e Event) JobEvent {
	return JobEvent{JobID: testID, Workspace: "sample", Operation: "rebuild", Event: e}
}

func TestDecodeRefusesWhatTheProtocolDoesNotHave(t *testing.T) {
	for name, c := range map[string]struct {
		from Side
		line string
		path string
	}{
		"an unknown type":               {Agent, `{"type":"greeting"}`, "/type"},
		"no type":                       {Agent, `{}`, "/type"},
		"an unknown member":             {Agent, `{"type":"ping","loud":true}`, "/loud"},
		"a member in another case":      {Agent, `{"type":"ping","Type":"pong"}`, "/Type"},
		"a repeated member":             {Agent, `{"type":"ping","type":"ping"}`, "/type"},
		"an unknown method":             {Controller, `{"type":"request","id":"` + testID + `","method":"format-disk","params":{}}`, "/method"},
		"another method's parameters":   {Controller, `{"type":"request","id":"` + testID + `","method":"cancel-job","params":{"workspace":"sample"}}`, "/params/workspace"},
		"another operation's":           {Controller, `{"type":"request","id":"` + testID + `","method":"start-job","params":{"operation":"commit","parameters":{"branch":"b"}}}`, "/params"},
		"a value of another type":       {Agent, `{"type":"job-event","jobId":7,` + ofJob + `"event":{"id":1,"at":"2026-01-01T00:00:00Z","type":"log","data":null}}`, "/jobId"},
		"a value out of its form":       {Agent, `{"type":"job-event","jobId":"7",` + ofJob + `"event":{"id":1,"at":"2026-01-01T00:00:00Z","type":"log","data":null}}`, "/jobId"},
		"a number below its minimum":    {Agent, `{"type":"job-event","jobId":"` + testID + `",` + ofJob + `"event":{"id":0,"at":"2026-01-01T00:00:00Z","type":"log","data":null}}`, "/event/id"},
		"a missing member":              {Agent, `{"type":"job-event","jobId":"` + testID + `",` + ofJob + `"event":{"id":1,"at":"2026-01-01T00:00:00Z","type":"log"}}`, "/event"},
		"null where nothing can be":     {Agent, `{"type":"inventory","host":null,"workspaces":[]}`, "/host"},
		"a reply with both outcomes":    {Agent, `{"type":"reply","id":"` + testID + `","method":"cancel-job","result":{},"error":{"kind":"k","message":"m"}}`, ""},
		"a reply with neither":          {Agent, `{"type":"reply","id":"` + testID + `","method":"cancel-job"}`, "/result"},
		"two messages on one line":      {Agent, `{"type":"ping"}{"type":"ping"}`, ""},
		"an empty line":                 {Agent, ``, ""},
		"text that is not UTF-8":        {Agent, "{\"type\":\"ping\xff\"}", "/type"},
		"a time that is none":           {Agent, `{"type":"reply","id":"` + testID + `","method":"pairing-token","result":{"token":"secret","expiresAt":"tomorrow"}}`, "/result/expiresAt"},
		"a controller's from the agent": {Agent, `{"type":"welcome","controllerVersion":"1"}`, "/type"},
		"an agent's from the controller": {Controller,
			`{"type":"job-event","jobId":"` + testID + `",` + ofJob + `"event":{"id":1,"at":"2026-01-01T00:00:00Z","type":"log","data":null}}`, "/type"},
		"a request the other side makes": {Agent, `{"type":"request","id":"` + testID + `","method":"cancel-job","params":{"jobId":"` + testID + `"}}`, "/method"},
		"a reply the other side makes":   {Controller, `{"type":"reply","id":"` + testID + `","method":"cancel-job","result":{}}`, "/method"},
	} {
		_, err := Decode(c.from, []byte(c.line))
		var invalid *InvalidError
		if !errors.As(err, &invalid) {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if invalid.Path != c.path {
			t.Errorf("%s: refused at %q (%v), not %q", name, invalid.Path, err, c.path)
		}
	}
}

// TestErrorsHoldNoValue decodes and encodes messages that hold a secret and
// are wrong in another way.
func TestErrorsHoldNoValue(t *testing.T) {
	const secret = "s3cret"
	for _, line := range []string{
		`{"type":"reply","id":"` + testID + `","method":"pairing-token","result":{"token":"` + secret + `","expiresAt":"` + secret + `"}}`,
		`{"type":"reply","id":"` + testID + `","method":"pairing-token","result":{"token":["` + secret + `"],"expiresAt":"2026-01-01T00:00:00Z"}}`,
		`{"type":"reply","id":"` + secret + `","method":"pairing-token","result":{"token":"` + secret + `","expiresAt":"2026-01-01T00:00:00Z"}}`,
		`{"type":"reply","id":"` + testID + `","method":"pairing-token","result":{"token":"` + secret + `"`,
		`{"type":"` + secret + `"}`,
	} {
		if _, err := Decode(Agent, []byte(line)); err == nil || strings.Contains(err.Error(), secret) {
			t.Errorf("%s: %v", line, err)
		}
	}
	_, err := Encode(Agent, Reply{ID: secret, Method: "pairing-token", Result: PairingTokenResult{Token: secret}})
	if err == nil || strings.Contains(err.Error(), secret) {
		t.Errorf("encoding: %v", err)
	}
}

func TestEncodeRefusesWhatTheOtherSideWould(t *testing.T) {
	for name, c := range map[string]struct {
		from Side
		m    Message
	}{
		"an ID that is none":            {Agent, JobEvent{JobID: "7", Workspace: "sample", Event: Event{ID: 1, Type: "log"}}},
		"another operation's":           {Controller, Request{testID, StartJob{JobID: testID, Operation: "commit", Assignment: Assignment{Workspace: "sample", WorkspaceID: testID, Role: RoleActive}, Parameters: NoParameters{}}}},
		"no parameters":                 {Controller, Request{testID, StartJob{JobID: testID, Operation: "start", Assignment: Assignment{Workspace: "sample", WorkspaceID: testID, Role: RoleActive}}}},
		"opaque text that is not JSON":  {Agent, jobEvent(Event{ID: 1, Type: "log", Data: json.RawMessage(`{`)})},
		"a request the other side asks": {Agent, Request{testID, CancelJob{testID}}},
		"a reply the other side gives":  {Controller, Reply{ID: testID, Method: "cancel-job", Result: CancelJobResult{}}},
		"another method's result":       {Agent, Reply{ID: testID, Method: "start-job", Result: CancelJobResult{}}},
		"an unknown method":             {Controller, Reply{ID: testID, Method: "format-disk", Result: CancelJobResult{}}},
		"a message the other side has":  {Agent, Goodbye{Replaced}},
	} {
		if _, err := Encode(c.from, c.m); err == nil {
			t.Errorf("%s is encoded", name)
		}
	}
}

// TestEncodeKeepsWhatItCarries checks that opaque values keep their text and
// that an empty list is never null.
func TestEncodeKeepsWhatItCarries(t *testing.T) {
	line, err := Encode(Agent, jobEvent(Event{ID: 1, Type: "interview", Data: json.RawMessage("{\n \"n\": 1.50, \"t\": \"<\\u003c\\/\" }")}))
	if want := `{"type":"job-event","jobId":"` + testID + `",` + ofJob + `"event":{"id":1,"at":"0001-01-01T00:00:00Z","type":"interview","data":{"n":1.50,"t":"<\u003c\/"}}}` + "\n"; err != nil || string(line) != want {
		t.Errorf("%s (%v), not %s", line, err, want)
	}
	line, err = Encode(Controller, Request{testID, Assign{Revision: 1, Assignments: []Assignment{{Workspace: "sample", WorkspaceID: testID, Role: RoleActive}}}})
	if err != nil || !strings.Contains(string(line), `"policies":[]`) || !strings.Contains(string(line), `"values":{}`) {
		t.Errorf("%s (%v)", line, err)
	}
	if _, err := Encode(Agent, Inventory{Host: Host{Architecture: "arm64", WorkspaceRoot: "/srv/workspaces"}}); err != nil {
		t.Errorf("an inventory of no workspace: %v", err)
	}
}

// designLimit is the most bytes the specification lets a message have, so that a
// test fails when the code's differ.
const designLimit = 64 << 20

// longLine is a message that has size bytes as a line, without its end, and
// the opaque value that makes it so.
func longLine(size int) (line, data []byte) {
	const head, tail = `{"type":"job-event","jobId":"` + testID + `",` + ofJob + `"event":{"id":1,"at":"0001-01-01T00:00:00Z","type":"log","data":`, `}}`
	data = []byte(`"` + strings.Repeat("x", size-len(head)-len(tail)-2) + `"`)
	return slices.Concat([]byte(head), data, []byte(tail)), data
}

func TestTheLargestMessageIsRead(t *testing.T) {
	t.Parallel()
	line, _ := longLine(designLimit)
	read, err := ReadLine(bufio.NewReaderSize(io.MultiReader(bytes.NewReader(line), strings.NewReader("\n")), 64<<10))
	if err != nil || !bytes.Equal(read, line) {
		t.Fatalf("read %d bytes, %v", len(read), err)
	}
	if _, err := Decode(Agent, read); err != nil {
		t.Error(err)
	}
	line = append(line, ' ')
	if _, err := ReadLine(bufio.NewReaderSize(io.MultiReader(bytes.NewReader(line), strings.NewReader("\n")), 64<<10)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("one byte more was read: %v", err)
	}
}

func TestTheLargestMessageIsSent(t *testing.T) {
	t.Parallel()
	want, data := longLine(designLimit)
	line, err := Encode(Agent, jobEvent(Event{ID: 1, Type: "log", Data: data}))
	if err != nil || !bytes.Equal(line, append(want, '\n')) {
		t.Errorf("a message of 64 MiB: %d bytes written, %v", len(line), err)
	}
}

func TestALargerMessageIsNotSent(t *testing.T) {
	t.Parallel()
	_, data := longLine(designLimit + 1)
	if _, err := Encode(Agent, jobEvent(Event{ID: 1, Type: "log", Data: data})); !errors.Is(err, ErrTooLarge) {
		t.Errorf("one byte more than 64 MiB: %v", err)
	}
}

// TestTheLargestValueFitsItsMessage checks that MaxValue leaves room for the
// rest of an event's message.
func TestTheLargestValueFitsItsMessage(t *testing.T) {
	t.Parallel()
	data := json.RawMessage(`"` + strings.Repeat("x", MaxValue-2) + `"`)
	event := JobEvent{JobID: testID, Workspace: strings.Repeat("\x01", 255), Operation: "apply-policies", Event: Event{ID: 1 << 60, Type: "interview", Data: data}}
	if _, err := Encode(Agent, event); err != nil {
		t.Error(err)
	}
}

// endless is a stream of one line that never ends. It fails a reader that goes
// on far past the limit.
type endless struct{ read int }

func (e *endless) Read(p []byte) (int, error) {
	if e.read > designLimit+1<<20 {
		return 0, errors.New("the reader goes on past the limit")
	}
	for i := range p {
		p[i] = 'x'
	}
	e.read += len(p)
	return len(p), nil
}

func TestReadLine(t *testing.T) {
	t.Parallel()
	r := bufio.NewReaderSize(strings.NewReader("one\n\n"+strings.Repeat("x", 100)+"\nrest"), 16)
	for _, want := range []string{"one", "", strings.Repeat("x", 100)} {
		if line, err := ReadLine(r); err != nil || string(line) != want {
			t.Errorf("%q (%v), not %q", line, err, want)
		}
	}
	if _, err := ReadLine(r); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("a line without its end: %v", err)
	}
	if _, err := ReadLine(r); !errors.Is(err, io.EOF) {
		t.Errorf("the end: %v", err)
	}
	long := &endless{}
	if _, err := ReadLine(bufio.NewReader(long)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("a line that never ends: %v", err)
	}
}

func TestHelloVersion(t *testing.T) {
	for line, want := range map[string]int{
		`{"type":"hello","protocol":1}`:                                   1,
		`{"type":"hello","protocol":4,"cluster":{"a":[1]},"host":"text"}`: 4,
		`{"protocol":0,"type":"hello"}`:                                   0,
	} {
		if got, err := HelloVersion([]byte(line)); err != nil || got != want {
			t.Errorf("%s: %d, %v", line, got, err)
		}
	}
	for _, line := range []string{`{"type":"ping","protocol":1}`, `{"type":"hello"}`, `{"type":"hello","protocol":"1"}`, `{"protocol":1}`, `hello`} {
		if _, err := HelloVersion([]byte(line)); err == nil {
			t.Errorf("%s is a hello", line)
		}
	}
}

func TestValidName(t *testing.T) {
	for name, want := range map[string]bool{"host-a": true, "a": true, "A.b_c-1": true, strings.Repeat("a", 128): true,
		"": false, "-a": false, ".a": false, "a b": false, "a\n": false, "é": false, strings.Repeat("a", 129): false} {
		if ValidName(name) != want {
			t.Errorf("%q: %v", name, !want)
		}
	}
}

// TestAWorkspaceKeepsItsName sends each name a workspace folder can have, and
// none that it cannot.
func TestAWorkspaceKeepsItsName(t *testing.T) {
	names := map[string]bool{"sample": true, "_notes": true, "café": true, "a+b": true, "my space": true, strings.Repeat("a", 255): true,
		"": false, ".shared": false, "a/b": false, "a\x00b": false, strings.Repeat("a", 256): false}
	for name, want := range names {
		for _, c := range []struct {
			from Side
			m    Message
		}{
			{Controller, Request{testID, StartJob{JobID: testID, Operation: "stop", Assignment: Assignment{Workspace: name, WorkspaceID: testID, Role: RoleActive}, Parameters: NoParameters{}}}},
			{Controller, Request{testID, PairingToken{Workspace: name}}},
			{Agent, Request{testID, RecordBackupRepository{JobID: testID, Workspace: name, WorkspaceID: testID}}},
			{Agent, JobEvent{JobID: testID, Workspace: name, Event: Event{ID: 1, Type: "log"}}},
			{Agent, WorkspaceReport{ReportedWorkspace{Workspace: name, State: "running"}}},
			{Agent, Hello{Host: Host{Architecture: "arm64", WorkspaceRoot: "/srv/workspaces"}, Jobs: []Job{{JobID: testID, Workspace: name}}, ProcessID: testID}},
		} {
			line, err := Encode(c.from, c.m)
			if (err == nil) != want {
				t.Errorf("%q in a %s: %v", name, c.m.messageType(), err)
				continue
			}
			if !want {
				continue
			}
			if _, err := Decode(c.from, line[:len(line)-1]); err != nil {
				t.Errorf("%q in a %s is not read: %v", name, c.m.messageType(), err)
			}
		}
		if (workspace.ValidName(name) == nil) != want && len(name) <= 255 {
			t.Errorf("%q: a workspace folder can have it: %v", name, !want)
		}
		if ValidWorkspaceName(name) != want {
			t.Errorf("%q is a workspace's name: %v", name, !want)
		}
	}
	// A folder can have it, and no message can.
	const bytes = "a\xff"
	if _, err := Encode(Agent, JobEvent{JobID: testID, Workspace: bytes, Event: Event{ID: 1, Type: "log"}}); err == nil || ValidWorkspaceName(bytes) {
		t.Errorf("%q: %v, %v", bytes, err, ValidWorkspaceName(bytes))
	}
}

func TestTimesKeepTheirInstant(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 5, 0, 5, time.FixedZone("", 3600))
	line, err := Encode(Agent, Reply{ID: testID, Method: "pairing-token", Result: PairingTokenResult{Token: "example", ExpiresAt: at}})
	if err != nil {
		t.Fatal(err)
	}
	m, err := Decode(Agent, line[:len(line)-1])
	if err != nil {
		t.Fatal(err)
	}
	if got := m.(Reply).Result.(PairingTokenResult).ExpiresAt; !got.Equal(at) {
		t.Errorf("%v, not %v", got, at)
	}
}
