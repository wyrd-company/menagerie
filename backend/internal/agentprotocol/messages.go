// ---
// relationships:
//   implements: agent-protocol
//   references: [controller-and-agents, workspace-moves]
// ---

package agentprotocol

import (
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"fmt"
	"slices"
	"time"
)

// Message is one line of a session: Hello, Welcome, Goodbye, Inventory,
// WorkspaceReport, JobEvent, Ping, Pong, Request or Reply.
type Message interface{ messageType() string }

// Report is a message an agent sends that has no reply.
type Report interface {
	Message
	report()
}

// Hello is an agent's first message. Encode adds the protocol version.
type Hello struct {
	// At is the agent's time as it sends this, by the clock of its jobs' events.
	At   time.Time `json:"at"`
	Host Host      `json:"host"`
	// Jobs are the jobs the agent's process knows, ended ones included.
	Jobs []Job `json:"jobs"`
	// AssignmentRevision is the revision of the assignments the agent stored,
	// 0 for none.
	AssignmentRevision int64 `json:"assignmentRevision"`
	// ProcessID is new for each process of the agent.
	ProcessID string `json:"processId"`
	// Takeover is the ID of an offer that is not settled.
	Takeover *string `json:"takeover"`
}

// Welcome is the controller's answer to a Hello it accepts.
type Welcome struct {
	ControllerVersion string `json:"controllerVersion"`
}

// Reason says why the controller ends a session.
type Reason string

// The reasons of a Goodbye.
const (
	ProtocolDiffers Reason = "protocol-differs"
	Replaced        Reason = "replaced"
	HostRemoved     Reason = "host-removed"
	ShuttingDown    Reason = "shutting-down"
)

// Goodbye is the controller's last message in a session it ends.
type Goodbye struct {
	Reason Reason `json:"reason"`
}

// Inventory is the whole host. A workspace it leaves out is not on the host.
type Inventory struct {
	Host       Host                `json:"host"`
	Workspaces []ReportedWorkspace `json:"workspaces"`
}

// WorkspaceReport is one workspace's entry of the inventory, sent again.
type WorkspaceReport struct {
	Report ReportedWorkspace `json:"report"`
}

// JobEvent is one event of a job, with whose job it is: the agent also starts
// jobs itself.
type JobEvent struct {
	JobID     string `json:"jobId"`
	Workspace string `json:"workspace"`
	Operation string `json:"operation"`
	Event     Event  `json:"event"`
}

// Ping asks the other side for a Pong.
type Ping struct{}

// Pong answers a Ping.
type Pong struct{}

// Request asks the other side to do what Params says.
type Request struct {
	ID     string
	Params Params
}

// Reply answers the Request with the same ID and method: with its Result, or
// with an Error.
type Reply struct {
	ID     string
	Method string
	Result Result
	Error  *Error
}

func (Hello) messageType() string           { return "hello" }
func (Welcome) messageType() string         { return "welcome" }
func (Goodbye) messageType() string         { return "goodbye" }
func (Inventory) messageType() string       { return "inventory" }
func (WorkspaceReport) messageType() string { return "workspace-report" }
func (JobEvent) messageType() string        { return "job-event" }
func (Ping) messageType() string            { return "ping" }
func (Pong) messageType() string            { return "pong" }
func (Request) messageType() string         { return "request" }
func (Reply) messageType() string           { return "reply" }

func (Inventory) report()       {}
func (WorkspaceReport) report() {}
func (JobEvent) report()        {}

// KindAssignmentOutdated refuses a start-job whose assignment is older than what a
// job has changed since. It decides nothing, and the controller sends the command
// again with the workspace's present assignment, so it reaches no manager.
const KindAssignmentOutdated = "assignment-outdated"

// Error is a refusal, with the kind and message the workspace API answers
// with.
type Error struct {
	Kind    string `json:"kind"`
	Message string `json:"message"`
	// Check names the failed registration check.
	Check string `json:"check,omitzero"`
	// ActiveJobID is the workspace's job in a workspace-busy refusal.
	ActiveJobID string `json:"activeJobId,omitzero"`
}

func (e *Error) Error() string { return e.Message }

// Credential is a GitHub App by its name, or an SSH key by its public key.
type Credential struct {
	GitHubApp string `json:"githubApp,omitzero"`
	SSHKey    string `json:"sshKey,omitzero"`
}

// Host is what an agent's host is.
type Host struct {
	MenagerieVersion string `json:"menagerieVersion"`
	Architecture     string `json:"architecture"`
	WorkspaceRoot    string `json:"workspaceRoot"`
	// FreeBytes is the free space of the workspace root's filesystem.
	FreeBytes int64 `json:"freeBytes"`
	// WorkspaceRootProblem is why the workspace root cannot be used now, nil while it
	// can. The state of every workspace is StateUnknown then.
	WorkspaceRootProblem *WorkspaceRootProblem `json:"workspaceRootProblem"`
	XolotlKeyPolicy      *string               `json:"xolotlKeyPolicy"`
	Credentials          []Credential          `json:"credentials"`
}

// WorkspaceRootProblem says that a workspace root cannot be listed, or that it is another
// folder than before in which none of the host's workspaces has its repository.
type WorkspaceRootProblem struct {
	Message string `json:"message"`
}

// Job is a job the agent's process knows, with its last event.
type Job struct {
	JobID       string `json:"jobId"`
	Workspace   string `json:"workspace"`
	Operation   string `json:"operation"`
	LastEventID int64  `json:"lastEventId"`
	Ended       bool   `json:"ended"`
}

// Event is one entry of a job's event stream, numbered as the job engine
// numbers it.
type Event struct {
	ID int64 `json:"id"`
	// At is when it happened, by the agent's clock.
	At   time.Time       `json:"at"`
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

// The roles of an assignment's folder.
const (
	RoleActive = "active"
	// RoleCreating is that of a workspace whose create has not ended. No folder is that
	// workspace but the one that the create makes.
	RoleCreating = "creating"
	// RoleOldCopy is only of the command of a remove-copy.
	RoleOldCopy = "old-copy"
)

// Assignment is what an agent needs to know about one workspace on its host.
type Assignment struct {
	Workspace string `json:"workspace"`
	// WorkspaceID is the workspace itself, where Workspace is a name that another can
	// have later. What the assignment gives is for the folder of this one alone.
	WorkspaceID      string            `json:"workspaceId"`
	Role             string            `json:"role"`
	Template         *Template         `json:"template"`
	BackupRepository *BackupRepository `json:"backupRepository"`
	Policies         []string          `json:"policies"`
	// SelectionImported is false while the controller does not have the
	// workspace's selection. Policies says nothing then: the agent changes no
	// binding, and reports what the workspace's binding holds.
	SelectionImported bool              `json:"selectionImported"`
	SelectionRevision int64             `json:"selectionRevision"`
	Values            map[string]string `json:"values"`
	// XolotlKey is the key's policy and name, as policy/name.
	XolotlKey *string `json:"xolotlKey"`
	// Applied is the template version last applied.
	Applied *AppliedVersion `json:"applied"`
}

// Template is an assignment's template.
type Template struct {
	ID string `json:"id"`
	// Source is what an applied record names the template by.
	Source      string      `json:"source"`
	Address     string      `json:"address"`
	RunnerImage *string     `json:"runnerImage"`
	Credential  *Credential `json:"credential"`
}

// BackupRepository is a Git repository workspaces back up to.
type BackupRepository struct {
	ID         string      `json:"id"`
	Name       string      `json:"name"`
	URL        string      `json:"url"`
	Credential *Credential `json:"credential"`
}

// AppliedVersion is the template version last applied to a workspace. Version
// is nil while it is unknown.
type AppliedVersion struct {
	Version *string `json:"version"`
	Commit  *string `json:"commit"`
}

// PinnedVersion is a template version with the tag and commit it was
// registered with. Commit is nil until a check records it.
type PinnedVersion struct {
	Version string  `json:"version"`
	Tag     string  `json:"tag"`
	Commit  *string `json:"commit"`
}

// The states of a reported workspace.
const (
	StateRunning     = "running"
	StateStopped     = "stopped"
	StateNoContainer = "no-container"
	// StateNoFolder is that of a workspace whose folder is gone. It is no longer on
	// the host when the report names nothing that it holds.
	StateNoFolder = "no-folder"
	// StateUnknown is that of a workspace of which the host cannot say more: Docker Engine
	// or the folder does not answer, or the workspace root cannot be used. Nothing is
	// concluded from it.
	StateUnknown = "unknown"
)

// ReportedWorkspace is what a host holds for one workspace.
type ReportedWorkspace struct {
	Workspace string `json:"workspace"`
	// WorkspaceID is the workspace that the folder is, nil for a folder of which the host
	// does not know it, as one that is discovered, and when there is no folder.
	WorkspaceID *string `json:"workspaceId"`
	// EndedWorkspaceID is the workspace that the host's assignments give this name, when
	// the host has found the folder of that one gone. A folder that is there then is of
	// another workspace.
	EndedWorkspaceID *string        `json:"endedWorkspaceId"`
	State            string         `json:"state"`
	ContainerID      *string        `json:"containerId"`
	AppliedRecord    *AppliedRecord `json:"appliedRecord"`
	BoundNames       []string       `json:"boundNames"`
	// XolotlKey is the name of the workspace's key, or, of a no-folder, that of one
	// it still holds.
	XolotlKey *string `json:"xolotlKey"`
	// Values are the per-binding values it has, imported or named by the agent.
	Values map[string]string `json:"values"`
	// AppliedRevision is the selection revision applied to the binding.
	AppliedRevision *int64 `json:"appliedRevision"`
	ApplyFailure    *Error `json:"applyFailure"`
	// FailedRevision is the selection revision that ApplyFailure is of.
	FailedRevision *int64 `json:"failedRevision"`
	// Binding is what the binding of its current name holds, only while the
	// controller does not have its selection. The controller takes it once.
	Binding *Binding `json:"binding"`
	// Removing says that a delete began to remove the folder.
	Removing bool `json:"removing"`
	// HeldFor is the move for which its source holds the workspace, from move-stop until
	// move-release or move-undo has ended.
	HeldFor *string `json:"heldFor"`
	// Copy says that the folder is a copy that a move left or is making, and no workspace.
	Copy *Copy `json:"copy"`
}

// The states of a Copy.
const (
	// CopyOld is what a move left on its source.
	CopyOld = "old"
	// CopyIncomplete is what a move has on its destination, until an assignment names the
	// workspace.
	CopyIncomplete = "incomplete"
)

// Copy is a folder that a move left or is making.
type Copy struct {
	State string `json:"state"`
	Bytes int64  `json:"bytes"`
	// Volumes are those that belong to it.
	Volumes []string  `json:"volumes"`
	At      time.Time `json:"at"`
}

// Binding is what a workspace's Wyrwood binding holds.
type Binding struct {
	Policies []string          `json:"policies"`
	Values   map[string]string `json:"values"`
}

// AppliedRecord is what a workspace folder's applied record says.
type AppliedRecord struct {
	Source string  `json:"source"`
	Ref    *string `json:"ref"`
	Commit string  `json:"commit"`
}

// Params are what a request asks for. Its type decides the method.
type Params interface{ Method() string }

// ParamsFor are the Params that a Result of type R answers.
type ParamsFor[R Result] interface {
	Params
	answeredBy(R)
}

// Result is what a request's answer holds.
type Result interface{ result() }

// The operations of the workspace API, as a StartJob names them.
const (
	OperationCreate        = "create"
	OperationStart         = "start"
	OperationStop          = "stop"
	OperationRebuild       = "rebuild"
	OperationUpgrade       = "upgrade"
	OperationChangeAnswers = "change-answers"
	OperationCommit        = "commit"
	OperationApplyBranch   = "apply-branch"
	OperationApplyPolicies = "apply-policies"
	OperationMoveBackup    = "move-backup"
	OperationDelete        = "delete"
	OperationRemoveCopy    = "remove-copy"
)

// The operations of the steps of a move. Each has a MoveID.
const (
	// OperationMoveBuild has the source back up the workspace's tracked changes, and then the
	// destination build its image from the backup branch.
	OperationMoveBuild = "move-build"
	// OperationMoveStop has the source hold the workspace and stop its containers.
	OperationMoveStop = "move-stop"
	// OperationMoveCopy copies the folder or a volume, with a job on each side.
	OperationMoveCopy = "move-copy"
	// OperationMoveStart has the destination start the workspace from the copy.
	OperationMoveStart = "move-start"
	// OperationMoveRelease has the destination take the workspace as its own, once an assignment
	// gives it that, and the source let go of it.
	OperationMoveRelease = "move-release"
	// OperationMoveUndo has the destination remove what it started, and then the source start what
	// had been running.
	OperationMoveUndo = "move-undo"
)

// MoveSteps are these operations.
var MoveSteps = []string{OperationMoveBuild, OperationMoveStop, OperationMoveCopy, OperationMoveStart, OperationMoveRelease, OperationMoveUndo}

// MoveStep says that an operation is a step of a move.
func MoveStep(operation string) bool { return slices.Contains(MoveSteps, operation) }

// The sides of a move.
const (
	SideSource      = "source"
	SideDestination = "destination"
)

// HostBegins says that a host begins jobs of this operation by itself: a commit, on its schedule
// and when the workspace socket asks for one. A job of any other is one that the controller asked
// for.
func HostBegins(operation string) bool { return operation == OperationCommit }

// StartJob starts a job. An agent that knows JobID answers as it did the
// first time. The error workspace-busy has ActiveJobID.
type StartJob struct {
	JobID      string     `json:"jobId"`
	Operation  string     `json:"operation"`
	Assignment Assignment `json:"assignment"`
	// MoveID is the move a job is a step of.
	MoveID string `json:"moveId,omitzero"`
	// Parameters are the operation's own: NoParameters unless a type below
	// names the operation.
	Parameters Parameters `json:"parameters"`
}

// StartJobResult says that the agent started the job.
type StartJobResult struct {
	JobID string `json:"jobId"`
}

// Parameters are an operation's own parameters.
type Parameters interface{ parameters() }

// NoParameters are those of an operation that has none.
type NoParameters struct{}

// CreateParameters are those of create.
type CreateParameters struct {
	Template PinnedVersion `json:"template"`
}

// UpgradeParameters are those of upgrade.
type UpgradeParameters struct {
	Template PinnedVersion `json:"template"`
	Reanswer bool          `json:"reanswer"`
}

// ChangeAnswersParameters are those of change-answers.
type ChangeAnswersParameters struct {
	// Template is the version the workspace has.
	Template PinnedVersion `json:"template"`
}

// CommitParameters are those of commit.
type CommitParameters struct {
	Message string `json:"message"`
}

// ApplyBranchParameters are those of apply-branch.
type ApplyBranchParameters struct {
	Branch string `json:"branch"`
	// Template is what a change of the applied record is checked against, or
	// nil for a workspace with no registered template.
	Template *BranchTemplate `json:"template"`
}

// BranchTemplate is a template's versions, for an apply-branch.
type BranchTemplate struct {
	Versions       []PinnedVersion `json:"versions"`
	CurrentVersion string          `json:"currentVersion"`
	CurrentMoved   bool            `json:"currentMoved"`
}

// MoveBackupParameters are those of move-backup.
type MoveBackupParameters struct {
	Destination BackupRepository `json:"destination"`
}

// RemoveCopyParameters are those of remove-copy.
type RemoveCopyParameters struct {
	Volumes []string `json:"volumes"`
}

// MoveParameters are those of each step of a move but move-copy.
type MoveParameters struct {
	Side string `json:"side"`
	// Volumes are the chosen volumes of the move.
	Volumes []string `json:"volumes"`
	// Bytes are what the plan measured, which a copy that stays is shown with.
	Bytes int64 `json:"bytes"`
	// Stopped says that the workspace was stopped when the move began, so move-start stops it
	// again once it has shown that it works.
	Stopped bool `json:"stopped"`
}

// MoveCopyParameters are those of move-copy: one side of the copy of the folder or of a volume.
type MoveCopyParameters struct {
	Side    string   `json:"side"`
	Volumes []string `json:"volumes"`
	Bytes   int64    `json:"bytes"`
	// CopyID is what both sides open their channel with. It is new for each pair of jobs.
	CopyID string `json:"copyId"`
	// Volume is the volume of this copy, nil for the folder.
	Volume *string `json:"volume"`
	// Checksum says that the destination has some of it already, so that the content of every
	// file is compared.
	Checksum bool `json:"checksum"`
}

// KindCopyEnded is what a move-copy fails with whose stream ended before it was done. The other
// side, or the connection, has the reason, so the controller shows it only when nothing else says
// one.
const KindCopyEnded = "copy-ended"

// KindAgentRestarted is what a job fails with whose agent's process ended. To a move that is no
// failure of its step, which is sent again.
const KindAgentRestarted = "agent-restarted"

// EventProgress is the type of the events with which the destination's move-copy says how far it
// is. Their data is a Progress.
const EventProgress = "progress"

// Progress is how far a copy is.
type Progress struct {
	Bytes   int64 `json:"bytes"`
	Percent int   `json:"percent"`
}

func (NoParameters) parameters()            {}
func (CreateParameters) parameters()        {}
func (UpgradeParameters) parameters()       {}
func (ChangeAnswersParameters) parameters() {}
func (CommitParameters) parameters()        {}
func (ApplyBranchParameters) parameters()   {}
func (MoveBackupParameters) parameters()    {}
func (RemoveCopyParameters) parameters()    {}
func (MoveParameters) parameters()          {}
func (MoveCopyParameters) parameters()      {}

// UnmarshalJSONFrom decodes the parameters as the type of the operation.
func (p *StartJob) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	type fields StartJob
	var raw struct {
		fields     `json:",embed"`
		Parameters jsontext.Value `json:"parameters"`
	}
	if err := jsonv2.UnmarshalDecode(dec, &raw); err != nil {
		return err
	}
	*p = StartJob(raw.fields)
	var err error
	switch opts := dec.Options(); p.Operation {
	case "create":
		p.Parameters, err = parametersAs[CreateParameters](raw.Parameters, opts)
	case "upgrade":
		p.Parameters, err = parametersAs[UpgradeParameters](raw.Parameters, opts)
	case OperationChangeAnswers:
		p.Parameters, err = parametersAs[ChangeAnswersParameters](raw.Parameters, opts)
	case "commit":
		p.Parameters, err = parametersAs[CommitParameters](raw.Parameters, opts)
	case "apply-branch":
		p.Parameters, err = parametersAs[ApplyBranchParameters](raw.Parameters, opts)
	case "move-backup":
		p.Parameters, err = parametersAs[MoveBackupParameters](raw.Parameters, opts)
	case OperationRemoveCopy:
		p.Parameters, err = parametersAs[RemoveCopyParameters](raw.Parameters, opts)
	case OperationMoveCopy:
		p.Parameters, err = parametersAs[MoveCopyParameters](raw.Parameters, opts)
	case OperationMoveBuild, OperationMoveStop, OperationMoveStart, OperationMoveRelease, OperationMoveUndo:
		p.Parameters, err = parametersAs[MoveParameters](raw.Parameters, opts)
	default:
		p.Parameters, err = parametersAs[NoParameters](raw.Parameters, opts)
	}
	if err != nil {
		return fmt.Errorf("parameters of %s: %w", p.Operation, err)
	}
	return nil
}

func parametersAs[P Parameters](raw jsontext.Value, opts jsonv2.Options) (Parameters, error) {
	var p P
	err := jsonv2.Unmarshal(raw, &p, opts)
	return p, err
}

// JobEvents asks for a job's events after a number, which come as JobEvent.
type JobEvents struct {
	JobID string `json:"jobId"`
	After int64  `json:"after"`
}

// JobEventsResult names the job's last event.
type JobEventsResult struct {
	LastEventID int64 `json:"lastEventId"`
}

// AnswerJob answers the question a job waits on.
type AnswerJob struct {
	JobID string `json:"jobId"`
	// AnswerID is new for each answer, and the same when one is sent again.
	AnswerID   string          `json:"answerId"`
	Session    json.RawMessage `json:"session"`
	Submission json.RawMessage `json:"submission"`
}

// AnswerJobResult is the template service's next reply.
type AnswerJobResult struct {
	Reply json.RawMessage `json:"reply"`
}

// CancelJob cancels a job.
type CancelJob struct {
	JobID string `json:"jobId"`
}

// CancelJobResult says that the job is cancelled.
type CancelJobResult struct{}

// Assign replaces every assignment of the agent. A revision not above the one
// it stored changes nothing.
type Assign struct {
	Revision    int64        `json:"revision"`
	Assignments []Assignment `json:"assignments"`
}

// AssignResult names the revision the agent has stored.
type AssignResult struct {
	Revision int64 `json:"revision"`
}

// PairingToken mints a T3 Code pairing token in a workspace's container. It is
// the one request that changes something and cannot be repeated: it names no
// change, so each one mints another token. When its reply is lost with the
// session, do not send it again. Fail the manager's request as host-offline: a
// manager who asks again gets a new token, and the lost one is unused and
// expires. An agent keeps no token to answer a repetition with.
type PairingToken struct {
	Workspace string `json:"workspace"`
}

// PairingTokenResult holds a secret: never store or log it.
type PairingTokenResult struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expiresAt"`
	// URL is the workspace's T3 Code address with the token, or nil when its container
	// names none.
	URL *string `json:"url"`
}

// Policies reads the host's Wyrwood grant and the policies inside it.
type Policies struct{}

// PoliciesResult is the host's grant, nil when it has none, and its policies.
type PoliciesResult struct {
	Grant    *Grant   `json:"grant"`
	Policies []Policy `json:"policies"`
}

// Grant is what an operator key may do.
type Grant struct {
	Agents   []string `json:"agents"`
	Policies []string `json:"policies"`
	Actions  []string `json:"actions"`
}

// Policy is a Wyrwood policy and the values a binding of it takes.
type Policy struct {
	Name       string   `json:"name"`
	ValueNames []string `json:"valueNames"`
}

// Credentials reads the host's current GitHub App and SSH key choices.
type Credentials struct{}

// CredentialsResult is the host's public credential choices and SSH agent status.
type CredentialsResult struct {
	GitHubApps []GitHubAppChoice `json:"githubApps"`
	SSHKeys    []SSHKeyChoice    `json:"sshKeys"`
	SSHAgent   *string           `json:"sshAgent"`
}

// GitHubAppChoice names an App and the server it authenticates to.
type GitHubAppChoice struct {
	Name   string `json:"name"`
	Server string `json:"server"`
}

// SSHKeyChoice names a key and its public identity.
type SSHKeyChoice struct {
	Name        string `json:"name"`
	Fingerprint string `json:"fingerprint"`
	PublicKey   string `json:"publicKey"`
}

// ReadTemplateAddress parses an address without contacting its Git host.
type ReadTemplateAddress struct {
	Address string `json:"address"`
}

// ReadTemplateAddressResult is the template service's interpretation of an address.
type ReadTemplateAddressResult struct {
	Source string  `json:"source"`
	Ref    *string `json:"ref"`
	Base   string  `json:"base"`
	URL    string  `json:"url"`
}

// CheckTemplate lists a template's versions, or checks one when Ref is given.
type CheckTemplate struct {
	Address    string      `json:"address"`
	Credential *Credential `json:"credential"`
	Ref        *string     `json:"ref"`
	Since      *string     `json:"since"`
	// Registration means a null credential is the manager's choice of none.
	Registration bool `json:"registration"`
}

// CheckTemplateResult is what a template's repository holds.
type CheckTemplateResult struct {
	Source   string         `json:"source"`
	Versions []FoundVersion `json:"versions"`
	Check    *VersionCheck  `json:"check"`
}

// FoundVersion is a version a template's repository has.
type FoundVersion struct {
	Version string `json:"version"`
	Tag     string `json:"tag"`
	Commit  string `json:"commit"`
}

// VersionCheck is what a check of one version found.
type VersionCheck struct {
	Commit     string `json:"commit"`
	Definition bool   `json:"definition"`
	Descends   *bool  `json:"descends"`
}

// CheckBackupRepository runs the checks of a backup repository's
// registration.
type CheckBackupRepository struct {
	URL        string      `json:"url"`
	Credential *Credential `json:"credential"`
}

// CheckBackupRepositoryResult says that every check passed.
type CheckBackupRepositoryResult struct{}

// PlanMove asks the source what the workspace needs, and the destination what
// it lacks.
type PlanMove struct {
	MoveID     string     `json:"moveId"`
	Side       string     `json:"side"`
	Assignment Assignment `json:"assignment"`
	Needs      *Needs     `json:"needs"`
	// Copies are, for the destination, the volumes to copy.
	Copies []string `json:"copies"`
}

// PlanMoveResult is what stops the move on that side, with Needs from the source, and FreeBytes and
// HasCopy from the destination.
type PlanMoveResult struct {
	// Refusals are every reason at once.
	Refusals []Error `json:"refusals"`
	// Needs is nil when a refusal says why the source cannot tell.
	Needs     *Needs `json:"needs,omitzero"`
	FreeBytes *int64 `json:"freeBytes,omitzero"`
	// HasCopy says that the destination has the folder, or a volume to copy, from an earlier move.
	HasCopy bool `json:"hasCopy"`
}

// Needs are what a workspace needs of a host it moves to.
type Needs struct {
	Bytes int64 `json:"bytes"`
	// Files are the entries of the folder.
	Files          int64    `json:"files"`
	Running        bool     `json:"running"`
	ContainerNames []string `json:"containerNames"`
	// Volumes are the workspace's own, and ExternalVolumes those that are not copied.
	Volumes         []Volume `json:"volumes"`
	ExternalVolumes []string `json:"externalVolumes"`
	BindSources     []string `json:"bindSources"`
	Networks        []string `json:"networks"`
}

// Volume is a named volume with its size.
type Volume struct {
	Name  string `json:"name"`
	Bytes int64  `json:"bytes"`
	// UsedBy are the running containers, none of the workspace's, that mount it. They could write
	// to it during a copy.
	UsedBy []string `json:"usedBy"`
}

// RecordBackupRepository is an agent's request at the final step of
// move-backup. The controller records it once for the job.
type RecordBackupRepository struct {
	JobID     string `json:"jobId"`
	Workspace string `json:"workspace"`
	// WorkspaceID is the workspace whose backups the job moved. Another can have its name by
	// the time that the controller is there to hear of it.
	WorkspaceID string `json:"workspaceId"`
	// RepositoryID is the registration that the job verified, at URL.
	RepositoryID string `json:"repositoryId"`
	URL          string `json:"url"`
}

// RecordBackupRepositoryResult says that it is recorded.
type RecordBackupRepositoryResult struct{}

// TakeOver offers the controller what an install of an earlier release
// registered. The reply comes once the offer is settled, which can wait for a
// manager or an operator. The same OfferID gets the same reply.
type TakeOver struct {
	OfferID            string                    `json:"offerId"`
	Templates          []OfferedTemplate         `json:"templates"`
	BackupRepositories []OfferedBackupRepository `json:"backupRepositories"`
	// PolicySettings is the settings document of the workspace API.
	PolicySettings json.RawMessage    `json:"policySettings"`
	Workspaces     []OfferedWorkspace `json:"workspaces"`
}

// OfferedTemplate is a template an install registered.
type OfferedTemplate struct {
	Source         string      `json:"source"`
	Address        string      `json:"address"`
	Name           string      `json:"name"`
	RunnerImage    *string     `json:"runnerImage"`
	Credential     *Credential `json:"credential"`
	CurrentVersion string      `json:"currentVersion"`
	CurrentTag     string      `json:"currentTag"`
	CurrentCommit  *string     `json:"currentCommit"`
}

// OfferedBackupRepository is a backup repository an install registered.
type OfferedBackupRepository struct {
	ID         string      `json:"id"`
	Name       string      `json:"name"`
	URL        string      `json:"url"`
	Credential *Credential `json:"credential"`
}

// OfferedWorkspace is a workspace of an install.
type OfferedWorkspace struct {
	Assignment         Assignment `json:"assignment"`
	TemplateSource     *string    `json:"templateSource"`
	BackupRepositoryID *string    `json:"backupRepositoryId"`
}

// TakeOverResult is what the controller took, and what it kept instead.
type TakeOverResult struct {
	Workspaces []string `json:"workspaces"`
	NameTaken  []string `json:"nameTaken"`
	Kept       []Kept   `json:"kept"`
}

// Kept is a registration or a setting the controller kept its own of.
type Kept struct {
	Kind    string `json:"kind"`
	Name    string `json:"name"`
	Message string `json:"message"`
}

func (StartJob) Method() string               { return "start-job" }
func (JobEvents) Method() string              { return "job-events" }
func (AnswerJob) Method() string              { return "answer-job" }
func (CancelJob) Method() string              { return "cancel-job" }
func (Assign) Method() string                 { return "assign" }
func (PairingToken) Method() string           { return "pairing-token" }
func (Policies) Method() string               { return "policies" }
func (Credentials) Method() string            { return "credentials" }
func (ReadTemplateAddress) Method() string    { return "read-template-address" }
func (CheckTemplate) Method() string          { return "check-template" }
func (CheckBackupRepository) Method() string  { return "check-backup-repository" }
func (PlanMove) Method() string               { return "plan-move" }
func (RecordBackupRepository) Method() string { return "record-backup-repository" }
func (TakeOver) Method() string               { return "take-over" }

func (StartJob) answeredBy(StartJobResult)                             {}
func (JobEvents) answeredBy(JobEventsResult)                           {}
func (AnswerJob) answeredBy(AnswerJobResult)                           {}
func (CancelJob) answeredBy(CancelJobResult)                           {}
func (Assign) answeredBy(AssignResult)                                 {}
func (PairingToken) answeredBy(PairingTokenResult)                     {}
func (Policies) answeredBy(PoliciesResult)                             {}
func (Credentials) answeredBy(CredentialsResult)                       {}
func (ReadTemplateAddress) answeredBy(ReadTemplateAddressResult)       {}
func (CheckTemplate) answeredBy(CheckTemplateResult)                   {}
func (CheckBackupRepository) answeredBy(CheckBackupRepositoryResult)   {}
func (PlanMove) answeredBy(PlanMoveResult)                             {}
func (RecordBackupRepository) answeredBy(RecordBackupRepositoryResult) {}
func (TakeOver) answeredBy(TakeOverResult)                             {}

func (StartJobResult) result()               {}
func (JobEventsResult) result()              {}
func (AnswerJobResult) result()              {}
func (CancelJobResult) result()              {}
func (AssignResult) result()                 {}
func (PairingTokenResult) result()           {}
func (PoliciesResult) result()               {}
func (CredentialsResult) result()            {}
func (ReadTemplateAddressResult) result()    {}
func (CheckTemplateResult) result()          {}
func (CheckBackupRepositoryResult) result()  {}
func (PlanMoveResult) result()               {}
func (RecordBackupRepositoryResult) result() {}
func (TakeOverResult) result()               {}
