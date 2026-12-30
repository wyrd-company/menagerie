// ---
// relationships:
//   implements: [controller-and-agents, workspace-api]
//   references: agent-protocol
// ---

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/applied"
	"github.com/wyrd-company/menagerie/backend/internal/gitcreds"
	"github.com/wyrd-company/menagerie/backend/internal/retry"
	"github.com/wyrd-company/menagerie/backend/internal/store"
)

// Offer is what managers registered in the data of an install that becomes an agent, and the
// workspaces of its host, for its new controller. It has no ID yet.
func Offer(tx *store.Tx, host string) (out agentprotocol.TakeOver, err error) {
	settings, err := tx.PolicySettings()
	if err != nil {
		return out, err
	}
	if out.PolicySettings, err = json.Marshal(settings); err != nil {
		return out, err
	}
	templates, err := tx.Templates()
	if err != nil {
		return out, err
	}
	for _, t := range templates {
		out.Templates = append(out.Templates, agentprotocol.OfferedTemplate{Source: t.Source, Address: t.Address, Name: t.Name, RunnerImage: optional(t.RunnerImage),
			Credential: credential(t.Credential), CurrentVersion: t.CurrentVersion, CurrentTag: t.CurrentTag, CurrentCommit: optional(t.CurrentCommit)})
	}
	repositories, err := tx.BackupRepositories()
	if err != nil {
		return out, err
	}
	for _, r := range repositories {
		out.BackupRepositories = append(out.BackupRepositories, agentprotocol.OfferedBackupRepository(BackupRepository(r)))
	}
	workspaces, err := assignments(tx, host)
	if err != nil {
		return out, err
	}
	for _, a := range workspaces {
		w := agentprotocol.OfferedWorkspace{Assignment: a}
		if a.Template != nil {
			w.TemplateSource = &a.Template.Source
		}
		if a.BackupRepository != nil {
			w.BackupRepositoryID = &a.BackupRepository.ID
		}
		out.Workspaces = append(out.Workspaces, w)
	}
	return out, nil
}

// ErrUnknownOffer means that a manager confirms an offer that the host does not make.
var ErrUnknownOffer = errors.New("this host does not make this offer")

// ErrUnknownHost means that no host has the name.
var ErrUnknownHost = errors.New("no approved host has this name")

// TakeoverChangedError refuses to confirm a takeover that would leave more names to other hosts
// than the manager has read.
type TakeoverChangedError struct{ Names []store.TakenName }

func (e *TakeoverChangedError) Error() string {
	var names []string
	for _, n := range e.Names {
		names = append(names, fmt.Sprintf("%s (on host %s)", n.Name, n.Host))
	}
	return "more names belong to workspaces of other hosts by now: " + strings.Join(names, ", ") + "; read the list of hosts again"
}

// KindTakeoverWaiting refuses what a manager asks of a host whose offer is not settled.
const KindTakeoverWaiting = "takeover-waiting"

func waits(host string) error {
	return &agentprotocol.Error{Kind: KindTakeoverWaiting, Message: fmt.Sprintf("host %s was a Menagerie of its own, and what it had has not been taken over yet; the list of hosts says what that waits for", host)}
}

// Copy is a folder of a host that is none of its workspaces: what a move left there, with its
// volumes, or a folder whose name a workspace of another host has. holder is the workspace that has
// the name, by its ID, and a new ID when none has. Its error is an *agentprotocol.Error: of
// KindUnknownCopy when the host has last reported no such folder, and of KindWorkspaceMoving while
// the host has a part in a move of that name.
func Copy(tx *store.Tx, host, name string) (holder string, volumes []string, err error) {
	moves, err := tx.MovesOn(host)
	if err != nil {
		return "", nil, err
	}
	for _, m := range moves {
		if m.Workspace == name {
			return "", nil, isMoving(m)
		}
	}
	report, found, err := tx.Report(host, name)
	if err != nil {
		return "", nil, err
	}
	on, err := tx.Host(name)
	if err != nil {
		return "", nil, err
	}
	switch isCopy := found && report.Copy != nil; {
	case !found || !report.HasFolder() || on == host || !isCopy && (on == "" || report.HeldFor != ""):
		return "", nil, &agentprotocol.Error{Kind: KindUnknownCopy, Message: fmt.Sprintf("host %s has no folder %s that a move left, or whose name a workspace on another host has", host, name)}
	case isCopy:
		volumes = report.Copy.Volumes
	}
	if holder, err = tx.WorkspaceID(name); holder == "" {
		holder = agentprotocol.NewID()
	}
	return holder, append([]string{}, volumes...), err
}

// KindUnknownCopy refuses to remove a folder that is no copy.
const KindUnknownCopy = "unknown-copy"

func isNoCopy(err error) bool {
	var refused *agentprotocol.Error
	return errors.As(err, &refused)
}

// HostTakeover is the last offer of a host as managers see it.
type HostTakeover struct {
	store.Takeover
	// NameTaken are the names that it brings and that workspaces of other hosts have, and
	// IsConfirmed says that a manager has left all of them to those. Of an offer that was settled
	// the report says it.
	NameTaken   []store.TakenName
	IsConfirmed bool
}

func takeoverOf(tx *store.Tx, host string) (*HostTakeover, error) {
	last, found, err := tx.Takeover(host)
	if err != nil || !found {
		return nil, err
	}
	out := &HostTakeover{Takeover: last}
	if last.Report != nil {
		return out, nil
	}
	if out.NameTaken, err = tx.Elsewhere(host, last.Brings.Workspaces); err != nil {
		return nil, err
	}
	out.IsConfirmed = len(unconfirmed(out.NameTaken, last.Confirmed)) == 0
	return out, nil
}

// unconfirmed are the names of these that are not among those that a manager named.
func unconfirmed(taken []store.TakenName, names []string) []store.TakenName {
	return slices.DeleteFunc(slices.Clone(taken), func(n store.TakenName) bool { return slices.Contains(names, n.Name) })
}

// ConfirmTakeover has a manager leave these names to the workspaces of other hosts that have
// them. The folders of the host with these names stay as they are, and nobody backs them up. The
// takeover goes on once nothing else is in its way. An offer that was settled is confirmed. The
// refusals are ErrUnknownHost, ErrUnknownOffer and a *TakeoverChangedError.
func (c *Controller) ConfirmTakeover(ctx context.Context, host, offer string, names []string) error {
	return c.opts.Data.Update(ctx, func(tx *store.Tx) error {
		if _, found, err := tx.Enrolled(host); err != nil {
			return err
		} else if !found {
			return ErrUnknownHost
		}
		now, found, err := tx.Takeover(host)
		if err != nil {
			return err
		}
		if !found || now.Offer != offer {
			return ErrUnknownOffer
		}
		if now.Report != nil {
			return nil
		}
		taken, err := tx.Elsewhere(host, now.Brings.Workspaces)
		if err != nil {
			return err
		}
		if more := unconfirmed(taken, names); len(more) > 0 {
			return &TakeoverChangedError{Names: more}
		}
		now.Confirmed = names
		return tx.SetTakeover(host, now)
	})
}

// askedAgain is how often a host is asked anew which credentials it offers while its offer waits.
const askedAgain = 30 * time.Second

// takeOver settles what a host offers that was an install of its own. The answer waits until it
// is settled, or the session ends, and the agent makes the same offer in the next one. All of it
// is taken in one transaction, with the report, so an offer whose answer was lost is answered
// again and not taken again.
func (c *Controller) takeOver(ctx context.Context, s *agentsession.Session, p agentprotocol.TakeOver) (none agentprotocol.TakeOverResult, err error) {
	host := s.Host()
	is := c.on(host)
	var offers offers
	var said string
	ask := time.NewTicker(askedAgain)
	defer ask.Stop()
	for {
		var now store.Takeover
		var taken []store.TakenName
		var speaks, again bool
		if err := retry.Until(ctx, c.logged("taking over what host "+host+" had registered"), func(ctx context.Context) error {
			return c.opts.Data.Update(ctx, func(tx *store.Tx) (err error) {
				if speaks, err = tx.Speaks(host, s.Key()); err != nil || !speaks {
					return err
				}
				now, taken, again, err = settleOffer(tx, host, p, offers)
				return err
			})
		}); err != nil {
			return none, err
		}
		if !speaks {
			// Nothing was taken. Its session ends now.
			<-ctx.Done()
			return none, ctx.Err()
		}
		if now.Report != nil {
			if again {
				c.opts.Logf("menagerie: host %s was taken over at %s, and hears so once more", host, now.At.Format(time.RFC3339))
			} else {
				c.opts.Logf("menagerie: took over from host %s: %s", host, now.Report)
				// The host can have been here before. Its next inventory is the first of these
				// workspaces, and applies the policies that joined.
				c.reports.forget(host)
			}
			is.joins()
			return answered(*now.Report), nil
		}
		if !offers.asked {
			offers = c.offersOf(ctx, s)
			continue
		}
		if text := whyItWaits(now, taken); text != said {
			c.opts.Logf("menagerie: the takeover of what host %s had registered waits: %s", host, text)
			said = text
		}
		select {
		case <-is.stirred:
		case <-ask.C:
			offers = c.offersOf(ctx, s)
		case <-ctx.Done():
			return none, ctx.Err()
		}
	}
}

// answered is what the agent hears of a report.
func answered(r store.TakeoverReport) agentprotocol.TakeOverResult {
	out := agentprotocol.TakeOverResult{Workspaces: r.Workspaces}
	for _, n := range r.NameTaken {
		out.NameTaken = append(out.NameTaken, n.Name)
	}
	for _, k := range r.Kept {
		out.Kept = append(out.Kept, agentprotocol.Kept(k))
	}
	return out
}

func whyItWaits(now store.Takeover, taken []store.TakenName) string {
	var why []string
	for _, n := range unconfirmed(taken, now.Confirmed) {
		why = append(why, fmt.Sprintf("a workspace of host %s has the name %s, which a manager has to confirm", n.Host, n.Name))
	}
	for _, l := range now.Lacks {
		why = append(why, fmt.Sprintf("the host does not offer %s, which %s has here", called(l.Credential), l.Name))
	}
	if now.Problem != "" {
		why = append(why, now.Problem)
	}
	return strings.Join(why, "; ")
}

// offers are the credentials that a host offers, or why it could not say.
type offers struct {
	asked   bool
	answer  agentprotocol.CredentialsResult
	problem string
}

func (c *Controller) offersOf(ctx context.Context, s *agentsession.Session) offers {
	answer, err := c.readCredentials(ctx, s)
	if err != nil {
		return offers{asked: true, problem: credentialsUnanswered(s.Host()).Message}
	}
	return offers{asked: true, answer: answer}
}

// lacks says that the host does not offer a credential, or why it could not say so.
func (o offers) lacks(of store.Credential) (lacks bool, unsaid string) {
	switch {
	case !o.asked:
		return false, "the host has not said yet which credentials it offers"
	case o.problem != "":
		return false, o.problem
	case of.Key != "" && o.answer.SSHAgent != nil:
		return false, "the host could not list its SSH keys: " + *o.answer.SSHAgent
	}
	return gitcreds.Lacks(o.answer, of), ""
}

// settleOffer takes an offer unless it has to wait, and records which. taken are the names that
// it brings and that other hosts have, and again says that it was taken before.
func settleOffer(tx *store.Tx, host string, p agentprotocol.TakeOver, offers offers) (now store.Takeover, taken []store.TakenName, again bool, err error) {
	before, found, err := tx.Takeover(host)
	if err != nil {
		return now, nil, false, err
	}
	if found && before.Offer == p.OfferID && before.Report != nil {
		return before, nil, true, nil
	}
	var settings store.PolicySettings
	if err := json.Unmarshal(p.PolicySettings, &settings); err != nil {
		return now, nil, false, fmt.Errorf("the policy settings of host %s: %w", host, err)
	}
	now = store.Takeover{Offer: p.OfferID, Brings: broughtBy(p, settings)}
	if before.Offer == p.OfferID {
		now.Confirmed = before.Confirmed
	}
	if taken, err = tx.Elsewhere(host, now.Brings.Workspaces); err != nil {
		return now, nil, false, err
	}
	if now.Lacks, now.Problem, err = lacks(tx, p, offers); err != nil {
		return now, nil, false, err
	}
	if len(unconfirmed(taken, now.Confirmed)) == 0 && len(now.Lacks) == 0 && now.Problem == "" {
		report, err := takeOffer(tx, host, p, settings, taken)
		if err != nil {
			return now, nil, false, err
		}
		now.Report, now.At = &report, time.Now().UTC().Truncate(time.Millisecond)
	} else if now.Problem != "" && !offers.asked {
		// The host is asked before anybody is shown that this waits.
		return now, taken, false, nil
	}
	return now, taken, false, tx.SetTakeover(host, now)
}

func broughtBy(p agentprotocol.TakeOver, settings store.PolicySettings) store.Brings {
	out := store.Brings{Workspaces: []string{}, Templates: []string{}, BackupRepositories: []string{}, PolicySettings: settings.Revision > 0}
	for _, w := range p.Workspaces {
		if w.Assignment.Role != agentprotocol.RoleCreating {
			out.Workspaces = append(out.Workspaces, w.Assignment.Workspace)
		}
	}
	for _, t := range p.Templates {
		out.Templates = append(out.Templates, t.Name)
	}
	for _, r := range p.BackupRepositories {
		out.BackupRepositories = append(out.BackupRepositories, r.Name)
	}
	return out
}

// lacks are the registrations here that the offer joins and whose credential the host does not
// offer: its workspaces would lose their backups and upgrades. One whose URL chooses the
// credential, as in an earlier release, names none.
func lacks(tx *store.Tx, p agentprotocol.TakeOver, offers offers) (out []store.LackedCredential, problem string, err error) {
	look := func(kind, name string, of store.Credential) {
		if of.IsZero() {
			return
		}
		switch lacks, unsaid := offers.lacks(of); {
		case unsaid != "":
			problem = unsaid
		case lacks:
			out = append(out, store.LackedCredential{Kind: kind, Name: name, Credential: of})
		}
	}
	for _, t := range p.Templates {
		switch here, err := tx.TemplateOf(t.Source); {
		case err == nil:
			look(store.KindTemplate, here.Name, here.Credential)
		case !errors.Is(err, store.ErrNoTemplate):
			return nil, "", err
		}
	}
	for _, r := range p.BackupRepositories {
		switch here, err := tx.BackupRepositoryAt(r.URL); {
		case err == nil:
			look(store.KindBackupRepository, here.Name, here.Credential)
		case !errors.Is(err, store.ErrNoBackupRepository):
			return nil, "", err
		}
	}
	return out, problem, nil
}

// takeOffer takes an offer whole. taken are the names that stay with other hosts.
func takeOffer(tx *store.Tx, host string, p agentprotocol.TakeOver, settings store.PolicySettings, taken []store.TakenName) (store.TakeoverReport, error) {
	out := store.TakeoverReport{Workspaces: []string{}, Replaced: []string{}, Unfinished: []string{}, Templates: []string{}, BackupRepositories: []string{}, NameTaken: taken, Kept: []store.Kept{}}
	if err := takeSettings(tx, host, settings, &out); err != nil {
		return out, err
	}
	templates := map[string]string{}
	for _, t := range p.Templates {
		id, err := takeTemplate(tx, t, &out)
		if err != nil {
			return out, err
		}
		templates[t.Source] = id
	}
	repositories := map[string]string{}
	for _, r := range p.BackupRepositories {
		id, err := takeRepository(tx, r, &out)
		if err != nil {
			return out, err
		}
		repositories[r.ID] = id
	}
	for _, w := range p.Workspaces {
		name := w.Assignment.Workspace
		if w.Assignment.Role == agentprotocol.RoleCreating {
			out.Unfinished = append(out.Unfinished, name)
			continue
		}
		if slices.ContainsFunc(taken, func(n store.TakenName) bool { return n.Name == name }) {
			continue
		}
		var template, repository string
		var known bool
		if w.TemplateSource != nil {
			if template, known = templates[*w.TemplateSource]; !known {
				return out, fmt.Errorf("host %s offers workspace %s without its template", host, name)
			}
		}
		if w.BackupRepositoryID != nil {
			if repository, known = repositories[*w.BackupRepositoryID]; !known {
				return out, fmt.Errorf("host %s offers workspace %s without its backup repository", host, name)
			}
		}
		if err := takeWorkspace(tx, host, w.Assignment, template, repository, &out); err != nil {
			return out, err
		}
		out.Workspaces = append(out.Workspaces, name)
	}
	return out, nil
}

// takeSettings takes the policy settings whole when nobody has changed those here and no other
// host has a workspace: its workspaces would get policies, and with them secrets, on the word of
// this host. Otherwise the settings here stay, and the report says what this host had.
func takeSettings(tx *store.Tx, host string, settings store.PolicySettings, out *store.TakeoverReport) error {
	here, err := tx.PolicySettings()
	if err != nil || settings.Revision == 0 {
		return err
	}
	had := inWords(settings)
	if had == inWords(here) {
		return nil
	}
	reason := "a manager has changed them here"
	if here.Revision == 0 {
		others, err := tx.WorkspacesElsewhere(host)
		if err != nil {
			return err
		}
		if !others {
			out.PolicySettings = true
			return tx.TakePolicySettings(settings)
		}
		reason = "other hosts have workspaces here"
	}
	out.Kept = append(out.Kept, store.Kept{Kind: store.KindPolicySettings, Name: "Policy settings",
		Message: fmt.Sprintf("The policy settings stay as they were here, because %s. This host had %s.", reason, had)})
	return nil
}

// inWords is what policy settings say.
func inWords(settings store.PolicySettings) string {
	said := []string{"no required policies"}
	if len(settings.Required) > 0 {
		said[0] = "the required policies " + strings.Join(slices.Sorted(slices.Values(settings.Required)), ", ")
	}
	for _, g := range settings.Groups {
		mode := "at least one of"
		if g.Mode == "single" {
			mode = "exactly one of"
		}
		said = append(said, fmt.Sprintf("the group %s with %s %s", g.Name, mode, strings.Join(g.Policies, ", ")))
	}
	return strings.Join(said, ", and ")
}

func takeTemplate(tx *store.Tx, t agentprotocol.OfferedTemplate, out *store.TakeoverReport) (id string, err error) {
	brought := store.Template{Name: t.Name, Address: t.Address, Source: t.Source, RunnerImage: value(t.RunnerImage), Credential: stored(t.Credential),
		CurrentVersion: t.CurrentVersion, CurrentTag: t.CurrentTag, CurrentCommit: value(t.CurrentCommit)}
	here, err := tx.TemplateOf(t.Source)
	if errors.Is(err, store.ErrNoTemplate) {
		added, err := tx.RegisterTemplate(brought)
		out.Templates = append(out.Templates, added.Name)
		return added.ID, err
	}
	if err != nil {
		return "", err
	}
	var kept []string
	switch {
	case applied.Newer(brought.CurrentVersion, here.CurrentVersion):
		kept = append(kept, fmt.Sprintf("Its current version is %s now, which this host had. It was %s here.", brought.CurrentVersion, here.CurrentVersion))
	case applied.Newer(here.CurrentVersion, brought.CurrentVersion):
		kept = append(kept, fmt.Sprintf("Its current version stays %s. This host had %s.", here.CurrentVersion, brought.CurrentVersion))
	}
	if brought.RunnerImage != here.RunnerImage {
		kept = append(kept, fmt.Sprintf("Its hooks run in %s. On this host they ran in %s.", image(here.RunnerImage), image(brought.RunnerImage)))
	}
	keep(out, store.KindTemplate, here.Name, brought.Name, here.Credential, brought.Credential, kept)
	return here.ID, tx.TakeVersion(here.ID, brought, applied.Newer)
}

func image(name string) string {
	if name == "" {
		return "the default runner image"
	}
	return name
}

func takeRepository(tx *store.Tx, r agentprotocol.OfferedBackupRepository, out *store.TakeoverReport) (id string, err error) {
	brought := store.BackupRepository{ID: r.ID, Name: r.Name, URL: r.URL, Credential: stored(r.Credential)}
	here, err := tx.BackupRepositoryAt(r.URL)
	if errors.Is(err, store.ErrNoBackupRepository) {
		added, err := tx.RegisterBackupRepository(brought)
		out.BackupRepositories = append(out.BackupRepositories, added.Name)
		return added.ID, err
	}
	if err != nil {
		return "", err
	}
	keep(out, store.KindBackupRepository, here.Name, brought.Name, here.Credential, brought.Credential, nil)
	return here.ID, nil
}

// keep reports how a registration that was here differs from the one that joined it.
func keep(out *store.TakeoverReport, kind, name, brought string, here, there store.Credential, kept []string) {
	if name != brought {
		kept = append(kept, fmt.Sprintf("It keeps its name. This host called it %s.", brought))
	}
	if here != there {
		kept = append(kept, fmt.Sprintf("It keeps %s. This host used %s.", called(here), called(there)))
	}
	if len(kept) > 0 {
		out.Kept = append(out.Kept, store.Kept{Kind: kind, Name: name, Message: strings.Join(kept, " ")})
	}
}

// called names a credential in a sentence.
func called(of store.Credential) string {
	if of.IsZero() {
		return "the credential that its URL chooses"
	}
	phrase := gitcreds.Phrase(of)
	if phrase == "" {
		return "the SSH key that is recorded, which cannot be read"
	}
	return "the" + strings.TrimPrefix(phrase, " with")
}

// takeWorkspace gives a workspace its data on its host. When the host has it here already, what
// managers decided of it here stays. When the host had another one of the name here, whose ID it
// does not have any more, that one goes: the folder is the workspace that the host brings.
func takeWorkspace(tx *store.Tx, host string, a agentprotocol.Assignment, template, repository string, out *store.TakeoverReport) error {
	id, err := tx.WorkspaceID(a.Workspace)
	if err != nil {
		return err
	}
	if id == a.WorkspaceID {
		here, _, err := tx.WorkspaceBackupRepository(a.Workspace)
		if err == nil && here.ID != repository {
			had := "no backup repository"
			if a.BackupRepository != nil {
				had = a.BackupRepository.Name
			}
			out.Kept = append(out.Kept, store.Kept{Kind: store.KindBackupRepository, Name: orNone(here.Name),
				Message: fmt.Sprintf("Workspace %s was here already and keeps it. This host had %s.", a.Workspace, had)})
		}
		return err
	}
	if id != "" {
		if err := tx.RemoveWorkspace(a.Workspace); err != nil {
			return err
		}
		out.Replaced = append(out.Replaced, a.Workspace)
	}
	w := store.TakenWorkspace{Name: a.Workspace, ID: a.WorkspaceID, Template: template, BackupRepository: repository,
		Policies: a.Policies, Imported: a.SelectionImported, Revision: a.SelectionRevision, Values: a.Values, Key: value(a.XolotlKey)}
	if a.Applied != nil {
		w.Applied = store.AppliedVersion{Version: value(a.Applied.Version), Commit: value(a.Applied.Commit)}
	}
	return tx.TakeWorkspace(host, w)
}

func orNone(name string) string {
	if name == "" {
		return "No backup repository"
	}
	return name
}

func stored(c *agentprotocol.Credential) store.Credential {
	if c == nil {
		return store.Credential{}
	}
	return store.Credential{App: c.GitHubApp, Key: c.SSHKey}
}
