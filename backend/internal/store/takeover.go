// ---
// relationships:
//   implements: [controller-and-agents, workspace-api]
// ---

package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"
)

// Takeover is what became of the last offer of a host: of what managers had registered while
// the host was an install of its own. It waits until Report is there.
type Takeover struct {
	// Offer is the ID that the host gave it.
	Offer string `json:"-"`
	// Brings names what is in it.
	Brings Brings `json:"brings"`
	// Confirmed are the names that a manager has left to the workspaces of other hosts.
	Confirmed []string `json:"confirmed,omitempty"`
	// Lacks are the registrations here whose credential the host does not offer, and Problem is
	// why the host could not say which it offers, "" while nothing depends on that.
	Lacks   []LackedCredential `json:"lacks,omitempty"`
	Problem string             `json:"problem,omitempty"`
	// Report is what was taken and what was kept instead, and At when, nil and zero before.
	Report *TakeoverReport `json:"report,omitempty"`
	At     time.Time       `json:"at,omitzero"`
}

// Brings names what an offer has.
type Brings struct {
	Workspaces         []string `json:"workspaces"`
	Templates          []string `json:"templates"`
	BackupRepositories []string `json:"backupRepositories"`
	// PolicySettings says that managers had changed them there.
	PolicySettings bool `json:"policySettings"`
}

// The kinds of what a controller keeps instead of what a host offers.
const (
	KindTemplate         = "template"
	KindBackupRepository = "backup-repository"
	KindPolicySettings   = "policy-settings"
)

// LackedCredential is a registration here whose credential a host does not offer.
type LackedCredential struct {
	Kind       string     `json:"kind"`
	Name       string     `json:"name"`
	Credential Credential `json:"credential"`
}

// TakenName is a name of a host's folder that a workspace of another host has.
type TakenName struct {
	Name string `json:"name"`
	Host string `json:"host"`
}

// TakeoverReport is what a controller took of an offer, and what it kept instead.
type TakeoverReport struct {
	// Workspaces are those that the host has here now, and Replaced those of them that had been
	// here on this host as other workspaces, whose data went.
	Workspaces []string `json:"workspaces"`
	Replaced   []string `json:"replaced"`
	// Unfinished are the workspaces whose create had not finished. They were not taken.
	Unfinished []string `json:"unfinishedCreates"`
	// Templates and BackupRepositories are the names of those that are new here.
	Templates          []string `json:"templates"`
	BackupRepositories []string `json:"backupRepositories"`
	PolicySettings     bool     `json:"policySettings"`
	// NameTaken are the folders that stay as they are, with the hosts that had their names then.
	NameTaken []TakenName `json:"nameTaken"`
	Kept      []Kept      `json:"kept"`
}

// String says it in a line of a log.
func (r TakeoverReport) String() string {
	names := func(of []string) string {
		if len(of) == 0 {
			return "none"
		}
		return strings.Join(of, ", ")
	}
	var taken []string
	for _, n := range r.NameTaken {
		taken = append(taken, n.Name+" (on host "+n.Host+")")
	}
	return fmt.Sprintf("workspaces: %s; templates: %s; backup repositories: %s; names that other hosts have: %s", names(r.Workspaces), names(r.Templates), names(r.BackupRepositories), names(taken))
}

// Kept is a registration or a setting that was here and stayed.
type Kept struct {
	Kind    string `json:"kind"`
	Name    string `json:"name"`
	Message string `json:"message"`
}

// Takeover is that of a host's last offer, and false when it made none.
func (t *Tx) Takeover(host string) (out Takeover, found bool, err error) {
	offer, err := t.holder(`SELECT offer FROM takeovers WHERE host = ?`, host)
	if err != nil || offer == "" {
		return out, false, err
	}
	raw, err := t.holder(`SELECT document FROM takeovers WHERE host = ?`, host)
	if err != nil {
		return out, false, err
	}
	out.Offer = offer
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return out, false, fmt.Errorf("Menagerie's data: the takeover of host %s: %w", host, err)
	}
	return out, true, nil
}

// SetTakeover records what became of a host's offer, in place of that of an earlier one. It
// changes nothing when that is what the data have.
func (t *Tx) SetTakeover(host string, now Takeover) error {
	before, found, err := t.Takeover(host)
	if err != nil || found && reflect.DeepEqual(before, now) {
		return err
	}
	raw, err := json.Marshal(now)
	if err != nil {
		return err
	}
	_, err = t.exec(`INSERT INTO takeovers (host, offer, document) VALUES (?, ?, ?)
		ON CONFLICT (host) DO UPDATE SET offer = excluded.offer, document = excluded.document`, host, now.Offer, string(raw))
	return err
}

// EndTakeover forgets an offer of a host that waits: its agent does not make it any more. The
// report of one that was settled stays.
func (t *Tx) EndTakeover(host string) error {
	now, found, err := t.Takeover(host)
	if err != nil || !found || now.Report != nil {
		return err
	}
	_, err = t.exec(`DELETE FROM takeovers WHERE host = ?`, host)
	return err
}

// Elsewhere are those of these names that a workspace of another host than this one has, one that
// is being created there included, in their order.
func (t *Tx) Elsewhere(host string, names []string) ([]TakenName, error) {
	out := []TakenName{}
	for _, name := range names {
		on, err := t.Host(name)
		if err != nil {
			return nil, err
		}
		if on != "" && on != host {
			out = append(out, TakenName{Name: name, Host: on})
		}
	}
	return out, nil
}

// WorkspacesElsewhere says that another host than this one has a workspace, one that is being
// created there included.
func (t *Tx) WorkspacesElsewhere(host string) (bool, error) {
	name, err := t.holder(`SELECT name FROM workspaces WHERE host != ? LIMIT 1`, host)
	return name != "", err
}

// TakenWorkspace is a workspace that a host brings, with what managers decided of it there.
// Template and BackupRepository are registrations here.
type TakenWorkspace struct {
	Name, ID, Template, BackupRepository string
	Policies                             []string
	// Imported says that Policies are its selection. Otherwise its binding has it.
	Imported bool
	// Revision is that of the selection where the host counted it, and Key the name of its
	// Xolotl key.
	Revision int64
	Values   map[string]string
	Key      string
	Applied  AppliedVersion
}

// TakeWorkspace gives a workspace that a host brings its data. No workspace has the name. The
// policies that are required here join its selection, which is another one only then.
func (t *Tx) TakeWorkspace(host string, w TakenWorkspace) error {
	if w.Values == nil {
		w.Values = map[string]string{}
	}
	values, err := json.Marshal(w.Values)
	if err != nil {
		return err
	}
	if _, err := t.exec(`INSERT INTO workspaces (name, id, host, template, backup_repository, policy_values, xolotl_key, applied_version, applied_commit)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, w.Name, w.ID, host, nullable(w.Template), nullable(w.BackupRepository), string(values), nullable(w.Key),
		nullable(w.Applied.Version), nullable(w.Applied.Commit)); err != nil {
		return err
	}
	settings, err := t.PolicySettings()
	if err != nil {
		return err
	}
	has, revision := settings.Required, w.Revision
	if w.Imported {
		has = with(w.Policies, settings.Required)
		if !slices.Equal(has, with(w.Policies, nil)) {
			revision++
		}
	}
	if err := t.replacePolicies(w.Name, has); err != nil {
		return err
	}
	_, err = t.exec(`UPDATE workspaces SET selection_revision = ?, selection_imported = ? WHERE name = ?`, revision, w.Imported, w.Name)
	return err
}

// with are these policies and those, each once and in name order.
func with(policies, more []string) []string {
	out := slices.Concat(policies, more)
	slices.Sort(out)
	return slices.Compact(out)
}

// TakePolicySettings makes the settings that a host brings those of this controller, whose own
// nobody has changed. The policies that they require join every workspace that is here.
func (t *Tx) TakePolicySettings(settings PolicySettings) error {
	next := int64(1)
	for _, g := range settings.Groups {
		next = max(next, g.ID+1)
	}
	raw, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	if _, err := t.exec(`UPDATE policy_settings SET document = ?, next_group_id = ? WHERE id = 1`, string(raw), next); err != nil {
		return err
	}
	// The host whose settings they are applies the policies of its workspaces with its first inventory.
	_, err = t.require(settings.Required)
	return err
}

// TemplateOf is the registered template of a source, or ErrNoTemplate.
func (t *Tx) TemplateOf(source string) (Template, error) {
	id, err := t.holder(`SELECT id FROM templates WHERE source = ?`, source)
	if err != nil {
		return Template{}, err
	}
	if id == "" {
		return Template{}, fmt.Errorf("%w: none has the source %s", ErrNoTemplate, source)
	}
	return t.Template(id)
}

// TakeVersion makes the current version of a template that a host brings that of a registered one,
// when it is newer, which newer decides. Nothing else of the registration changes.
func (t *Tx) TakeVersion(id string, brought Template, newer func(a, b string) bool) error {
	_, err := t.advanceTemplate(id, brought.CurrentVersion, brought.CurrentTag, brought.CurrentCommit, newer)
	if errors.Is(err, ErrNotNewer) {
		return nil
	}
	return err
}
