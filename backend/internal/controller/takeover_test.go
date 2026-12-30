package controller_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentsession"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// These tests have a host offer what managers had registered there as an install of its own. The
// agent is a double, so that each test says what is offered and when.

const (
	kitSource = "github.com/example-org/kit"
	ownURL    = "https://git.example.invalid/own.git"
	// ownKey is an SSH key that the host offers, and ownPrint its fingerprint.
	ownKey   = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOEvf20pNjEjkZdmFY/Axs4VmbuRroRzF3BmTGXuR0jw"
	ownPrint = "SHA256:/eMBrCSwXSt2+qBOYIQaa6zG5e/Ev6D+jXB7bCUMmgw"
)

// offerer is the agent of an install.
type offerer struct {
	*peer
	offer agentprotocol.TakeOver
	// answers has what the controller answered to each offer, and when nothing came, the error.
	answers chan any
}

// joins connects an install that has something to hand over. Its agent makes the offer in each
// session until it hears the answer.
func (r *rig) joins(host string, offer agentprotocol.TakeOver, offers ...func(*agentprotocol.CredentialsResult)) *offerer {
	r.Helper()
	if offer.OfferID == "" {
		offer.OfferID = agentprotocol.NewID()
	}
	if offer.PolicySettings == nil {
		offer.PolicySettings = json.RawMessage(`{"required":[],"groups":[],"revision":0}`)
	}
	o := &offerer{peer: r.peerOn(host), offer: offer, answers: make(chan any, 8)}
	o.hello.Takeover = &o.offer.OfferID
	first := agentprotocol.CredentialsResult{GitHubApps: []agentprotocol.GitHubAppChoice{{Name: "own", Server: "https://git.example.invalid"}}, SSHKeys: []agentprotocol.SSHKeyChoice{{Name: "own", PublicKey: ownKey}}}
	for _, change := range offers {
		change(&first)
	}
	o.gives(func(of *agentprotocol.CredentialsResult) { *of = first })
	o.assigned = agentprotocol.Assign{}
	o.makes()
	return o
}

// gives changes the credentials that the host offers.
func (o *offerer) gives(change func(*agentprotocol.CredentialsResult)) {
	o.mu.Lock()
	defer o.mu.Unlock()
	change(&o.offers)
}

// makes connects the agent anew and has it make its offer.
func (o *offerer) makes() {
	o.Helper()
	o.returns()
	o.asks()
}

func (o *offerer) asks() {
	s := o.session
	go func() {
		out, err := agentsession.Call(o.Context(), s, o.offer)
		if err != nil {
			o.answers <- err
			return
		}
		o.answers <- out
	}()
	synctest.Wait()
}

// answered is what the controller answered, and nil while it has not.
func (o *offerer) answered() any {
	synctest.Wait()
	select {
	case a := <-o.answers:
		return a
	default:
		return nil
	}
}

// taken is the answer to an offer that was taken.
func (o *offerer) taken() agentprotocol.TakeOverResult {
	o.Helper()
	switch a := o.answered().(type) {
	case agentprotocol.TakeOverResult:
		return a
	case nil:
		o.Fatalf("the offer waits: %+v", o.takeover())
	default:
		o.Fatalf("the agent gets %v", a)
	}
	return agentprotocol.TakeOverResult{}
}

func (o *offerer) takeover() *controller.HostTakeover {
	o.Helper()
	hosts, _, err := o.hosts.Enrolled(o.Context())
	if err != nil {
		o.Fatal(err)
	}
	for _, h := range hosts {
		if h.Name == o.network.Name {
			return h.Takeover
		}
	}
	return nil
}

func offered(name string, change ...func(*agentprotocol.OfferedWorkspace)) agentprotocol.OfferedWorkspace {
	w := agentprotocol.OfferedWorkspace{Assignment: agentprotocol.Assignment{Workspace: name, WorkspaceID: idOf("brought " + name), Role: agentprotocol.RoleActive, SelectionImported: true, SelectionRevision: 4}}
	for _, c := range change {
		c(&w)
	}
	return w
}

func idOf(name string) string {
	return fmt.Sprintf("%032x", []byte(fmt.Sprintf("%16.16s", name)))[:32]
}

// everything is all that managers see of the data, in words.
func everything(r *rig) string {
	r.Helper()
	var out []string
	if err := r.data.Update(r.Context(), func(tx *store.Tx) error {
		out = nil
		settings, err := tx.PolicySettings()
		if err != nil {
			return err
		}
		raw, _ := json.Marshal(settings)
		out = append(out, "settings "+string(raw))
		templates, err := tx.Templates()
		if err != nil {
			return err
		}
		for _, t := range templates {
			out = append(out, fmt.Sprintf("template %s: %s at %s (%s %s), %s, credential %s, runner image %q", t.ID, t.Name, t.CurrentVersion, t.CurrentTag, t.CurrentCommit, t.Address, t.Credential.App+t.Credential.Key, t.RunnerImage))
		}
		repositories, err := tx.BackupRepositories()
		if err != nil {
			return err
		}
		for _, b := range repositories {
			out = append(out, fmt.Sprintf("repository %s: %s at %s, credential %s", b.ID, b.Name, b.URL, b.Credential.App+b.Credential.Key))
		}
		names, err := tx.Workspaces()
		if err != nil {
			return err
		}
		for _, name := range names {
			on, _ := tx.Host(name)
			id, _ := tx.WorkspaceID(name)
			template, _ := tx.WorkspaceTemplate(name)
			repository, _, _ := tx.WorkspaceBackupRepository(name)
			applied, _ := tx.AppliedVersion(name)
			s, err := tx.Selection(name)
			if err != nil {
				return err
			}
			which := "brought"
			if id != idOf("brought "+name) {
				which = "another"
			}
			out = append(out, fmt.Sprintf("workspace %s on %s, %s: template %s at %s, backups %s, policies %v at %d, imported %t, values %v, key %s", name, on, which, template, applied.Version+applied.Commit, repository.ID, s.Policies, s.Revision, s.Imported, s.Values, s.Key))
		}
		return nil
	}); err != nil {
		r.Fatal(err)
	}
	return strings.Join(out, "\n")
}

func kit(change ...func(*agentprotocol.OfferedTemplate)) agentprotocol.OfferedTemplate {
	commit := "c100"
	t := agentprotocol.OfferedTemplate{Source: kitSource, Address: "gh:example-org/kit", Name: "Kit", Credential: &agentprotocol.Credential{GitHubApp: "own"}, CurrentVersion: "1.0.0", CurrentTag: "v1.0.0", CurrentCommit: &commit}
	for _, c := range change {
		c(&t)
	}
	return t
}

func registers(t store.Template) func(*store.Tx) error {
	return func(tx *store.Tx) error { _, err := tx.RegisterTemplate(t); return err }
}

func backsUpTo(b store.BackupRepository) func(*store.Tx) error {
	return func(tx *store.Tx) error { _, err := tx.RegisterBackupRepository(b); return err }
}

func requires(policies string, revision int) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"required":[%s],"groups":[{"id":3,"name":"Git","mode":"single","policies":["read","write"]}],"revision":%d}`, policies, revision))
}

// TestWhatAControllerTakesOfAnOffer has the rules for each thing that both sides can have.
func TestWhatAControllerTakesOfAnOffer(t *testing.T) {
	registered := store.Template{Name: "Workspace kit", Address: "https://github.com/example-org/kit", Source: kitSource, Credential: store.Credential{Key: ownKey}, RunnerImage: "runner:here", CurrentVersion: "1.0.0", CurrentTag: "1.0.0", CurrentCommit: "c100"}
	at := func(version string) store.Template {
		out := registered
		out.CurrentVersion, out.CurrentTag, out.CurrentCommit = version, version, "here"
		return out
	}
	same := func(t store.Template) store.Template {
		t.Name, t.Credential, t.RunnerImage = "Kit", store.Credential{App: "own"}, ""
		return t
	}
	own := agentprotocol.OfferedBackupRepository{ID: "backups", Name: "Backups", URL: ownURL, Credential: &agentprotocol.Credential{GitHubApp: "own"}}
	backs := func(w *agentprotocol.OfferedWorkspace) {
		w.BackupRepositoryID = &own.ID
		w.Assignment.BackupRepository = &agentprotocol.BackupRepository{ID: own.ID, Name: own.Name, URL: own.URL, Credential: own.Credential}
	}
	source := kitSource
	uses := func(w *agentprotocol.OfferedWorkspace) { w.TemplateSource = &source }
	selects := func(policies ...string) func(*agentprotocol.OfferedWorkspace) {
		return func(w *agentprotocol.OfferedWorkspace) { w.Assignment.Policies = policies }
	}
	const (
		nothing = `settings {"required":[],"groups":[],"revision":0}`
		theirs  = `settings {"required":["base"],"groups":[{"id":3,"name":"Git","mode":"single","policies":["read","write"]}],"revision":7}`
		bare    = "workspace alpha on site-b, brought: template  at , backups , policies [] at 4, imported true, values map[], key "
	)
	changed := func(tx *store.Tx) error {
		return tx.TakePolicySettings(store.PolicySettings{Required: []string{"here"}, Groups: []store.PolicyGroup{}, Revision: 2})
	}
	const here = `settings {"required":["here"],"groups":[],"revision":2}`
	for name, c := range map[string]struct {
		has   []func(*store.Tx) error
		offer agentprotocol.TakeOver
		// want is what the data say, and report what the report says beside the workspaces.
		want   []string
		report string
	}{
		"an install without anything": {want: []string{nothing}},
		"a template that is new here": {
			offer: agentprotocol.TakeOver{Templates: []agentprotocol.OfferedTemplate{kit()}, Workspaces: []agentprotocol.OfferedWorkspace{offered("alpha", uses, func(w *agentprotocol.OfferedWorkspace) {
				version, commit := "0.9.0", "c090"
				w.Assignment.Applied = &agentprotocol.AppliedVersion{Version: &version, Commit: &commit}
			})}},
			want:   []string{nothing, "template kit: Kit at 1.0.0 (v1.0.0 c100), gh:example-org/kit, credential own, runner image \"\"", strings.Replace(bare, "template  at ", "template kit at 0.9.0c090", 1)},
			report: "templates Kit",
		},
		"a template whose version no check has reached": {
			offer: agentprotocol.TakeOver{Templates: []agentprotocol.OfferedTemplate{kit(func(t *agentprotocol.OfferedTemplate) { t.CurrentCommit, t.Credential = nil, nil })}},
			want:  []string{nothing, "template kit: Kit at 1.0.0 (v1.0.0 ), gh:example-org/kit, credential , runner image \"\""}, report: "templates Kit",
		},
		"a template of the same version, all else kept": {
			has:    []func(*store.Tx) error{registers(registered)},
			offer:  agentprotocol.TakeOver{Templates: []agentprotocol.OfferedTemplate{kit()}, Workspaces: []agentprotocol.OfferedWorkspace{offered("alpha", uses)}},
			want:   []string{nothing, "template workspace-kit: Workspace kit at 1.0.0 (1.0.0 c100), https://github.com/example-org/kit, credential " + ownKey + ", runner image \"runner:here\"", strings.Replace(bare, "template ", "template workspace-kit", 1)},
			report: "kept template Workspace kit: Its hooks run in runner:here. On this host they ran in the default runner image. It keeps its name. This host called it Kit. It keeps the SSH key " + ownPrint + ". This host used the GitHub App own.",
		},
		"a template of an older version": {
			has:   []func(*store.Tx) error{registers(same(at("1.10.0")))},
			offer: agentprotocol.TakeOver{Templates: []agentprotocol.OfferedTemplate{kit(func(t *agentprotocol.OfferedTemplate) { t.CurrentVersion = "1.9.0" })}},
			want:  []string{nothing, "template kit: Kit at 1.10.0 (1.10.0 here), https://github.com/example-org/kit, credential own, runner image \"\""}, report: "kept template Kit: Its current version stays 1.10.0. This host had 1.9.0.",
		},
		"a template of a newer version": {
			has:   []func(*store.Tx) error{registers(same(at("1.9.0")))},
			offer: agentprotocol.TakeOver{Templates: []agentprotocol.OfferedTemplate{kit(func(t *agentprotocol.OfferedTemplate) { t.CurrentVersion = "1.10.0" })}},
			want:  []string{nothing, "template kit: Kit at 1.10.0 (v1.0.0 c100), https://github.com/example-org/kit, credential own, runner image \"\""}, report: "kept template Kit: Its current version is 1.10.0 now, which this host had. It was 1.9.0 here.",
		},
		"a backup repository that is new here": {
			offer: agentprotocol.TakeOver{BackupRepositories: []agentprotocol.OfferedBackupRepository{own}, Workspaces: []agentprotocol.OfferedWorkspace{offered("alpha", backs)}},
			want:  []string{nothing, "repository backups: Backups at " + ownURL + ", credential own", strings.Replace(bare, "backups ,", "backups backups,", 1)}, report: "repositories Backups",
		},
		"a backup repository whose ID another has": {
			has:   []func(*store.Tx) error{backsUpTo(store.BackupRepository{Name: "Backups", URL: "https://git.example.invalid/another.git"})},
			offer: agentprotocol.TakeOver{BackupRepositories: []agentprotocol.OfferedBackupRepository{own}, Workspaces: []agentprotocol.OfferedWorkspace{offered("alpha", backs)}},
			want: []string{nothing, "repository backups: Backups at https://git.example.invalid/another.git, credential ", "repository backups-2: Backups at " + ownURL + ", credential own",
				strings.Replace(bare, "backups ,", "backups backups-2,", 1)}, report: "repositories Backups",
		},
		"a backup repository whose ID a removed one had": {
			has: []func(*store.Tx) error{backsUpTo(store.BackupRepository{ID: "backups", Name: "Old", URL: "https://git.example.invalid/another.git"})},
			// The test removes it before the offer.
			offer: agentprotocol.TakeOver{BackupRepositories: []agentprotocol.OfferedBackupRepository{own}, Workspaces: []agentprotocol.OfferedWorkspace{offered("alpha", backs)}},
			want:  []string{nothing, "repository backups-2: Backups at " + ownURL + ", credential own", strings.Replace(bare, "backups ,", "backups backups-2,", 1)}, report: "repositories Backups",
		},
		"a backup repository of the same URL": {
			has:    []func(*store.Tx) error{backsUpTo(store.BackupRepository{Name: "Shared", URL: ownURL})},
			offer:  agentprotocol.TakeOver{BackupRepositories: []agentprotocol.OfferedBackupRepository{own}, Workspaces: []agentprotocol.OfferedWorkspace{offered("alpha", backs)}},
			want:   []string{nothing, "repository shared: Shared at " + ownURL + ", credential ", strings.Replace(bare, "backups ,", "backups shared,", 1)},
			report: "kept backup-repository Shared: It keeps its name. This host called it Backups. It keeps the credential that its URL chooses. This host used the GitHub App own.",
		},
		"settings that nobody has changed here": {
			offer: agentprotocol.TakeOver{PolicySettings: requires(`"base"`, 7), Workspaces: []agentprotocol.OfferedWorkspace{offered("alpha", selects("base", "read"))}},
			want:  []string{theirs, strings.Replace(bare, "[]", "[base read]", 1)}, report: "settings",
		},
		"settings that a manager has changed here": {
			has:    []func(*store.Tx) error{changed},
			offer:  agentprotocol.TakeOver{PolicySettings: requires(`"base"`, 7), Workspaces: []agentprotocol.OfferedWorkspace{offered("alpha", selects("base", "read"))}},
			want:   []string{here, strings.Replace(bare, "[] at 4", "[base here read] at 5", 1)},
			report: "kept policy-settings Policy settings: The policy settings stay as they were here, because a manager has changed them here. This host had the required policies base, and the group Git with exactly one of read, write.",
		},
		"settings where another host has a workspace": {
			has:    []func(*store.Tx) error{func(tx *store.Tx) error { return tx.AddWorkspace("elsewhere", "site-c") }},
			offer:  agentprotocol.TakeOver{PolicySettings: requires(`"base"`, 7), Workspaces: []agentprotocol.OfferedWorkspace{offered("alpha", selects("base"))}},
			want:   []string{nothing, strings.Replace(bare, "[]", "[base]", 1), "workspace elsewhere on site-c, another: template  at , backups , policies [] at 0, imported true, values map[], key "},
			report: "kept policy-settings Policy settings: The policy settings stay as they were here, because other hosts have workspaces here. This host had the required policies base, and the group Git with exactly one of read, write.",
		},
		"settings where another host is creating one": {
			has: []func(*store.Tx) error{func(tx *store.Tx) error {
				return tx.BeginCreate(store.Create{Workspace: "elsewhere", Host: "site-c", Job: "job", Process: "process"}, "", "")
			}},
			offer:  agentprotocol.TakeOver{PolicySettings: requires(`"base"`, 7)},
			want:   []string{nothing, "workspace elsewhere on site-c, another: template  at , backups , policies [] at 0, imported true, values map[], key "},
			report: "kept policy-settings Policy settings: The policy settings stay as they were here, because other hosts have workspaces here. This host had the required policies base, and the group Git with exactly one of read, write.",
		},
		"settings that nobody had changed there": {
			has: []func(*store.Tx) error{changed}, want: []string{here},
		},
		"the same settings": {
			has: []func(*store.Tx) error{func(tx *store.Tx) error {
				var s store.PolicySettings
				return errors.Join(json.Unmarshal(requires(`"base"`, 9), &s), tx.TakePolicySettings(s))
			}},
			offer: agentprotocol.TakeOver{PolicySettings: requires(`"base"`, 7)}, want: []string{strings.Replace(theirs, `:7}`, `:9}`, 1)},
		},
		"a workspace with all that it had": {
			offer: agentprotocol.TakeOver{Workspaces: []agentprotocol.OfferedWorkspace{offered("alpha", selects("write", "read"), func(w *agentprotocol.OfferedWorkspace) {
				key := "workspaces/alpha"
				w.Assignment.XolotlKey, w.Assignment.Values = &key, map[string]string{"team": "crew"}
			})}},
			want: []string{nothing, "workspace alpha on site-b, brought: template  at , backups , policies [read write] at 4, imported true, values map[team:crew], key workspaces/alpha"},
		},
		"a workspace whose selection only its binding has": {
			has:   []func(*store.Tx) error{changed},
			offer: agentprotocol.TakeOver{Workspaces: []agentprotocol.OfferedWorkspace{offered("alpha", func(w *agentprotocol.OfferedWorkspace) { w.Assignment.SelectionImported = false })}},
			want:  []string{here, strings.Replace(bare, "[] at 4, imported true", "[here] at 4, imported false", 1)},
		},
		"a workspace whose create had not finished": {
			offer: agentprotocol.TakeOver{Workspaces: []agentprotocol.OfferedWorkspace{offered("alpha"), offered("half", func(w *agentprotocol.OfferedWorkspace) { w.Assignment.Role = agentprotocol.RoleCreating })}},
			want:  []string{nothing, bare}, report: "unfinished half",
		},
		"an unfinished create whose name another host has": {
			has:   []func(*store.Tx) error{func(tx *store.Tx) error { return tx.AddWorkspace("half", "site-c") }},
			offer: agentprotocol.TakeOver{Workspaces: []agentprotocol.OfferedWorkspace{offered("half", func(w *agentprotocol.OfferedWorkspace) { w.Assignment.Role = agentprotocol.RoleCreating })}},
			want:  []string{nothing, "workspace half on site-c, another: template  at , backups , policies [] at 0, imported true, values map[], key "}, report: "unfinished half",
		},
		"a workspace that the host has here already": {
			has: []func(*store.Tx) error{backsUpTo(store.BackupRepository{Name: "Here", URL: "https://git.example.invalid/here.git"}), func(tx *store.Tx) error {
				return tx.TakeWorkspace("site-b", store.TakenWorkspace{Name: "alpha", ID: idOf("brought alpha"), BackupRepository: "here", Policies: []string{"chosen here"}, Imported: true, Revision: 9})
			}},
			offer:  agentprotocol.TakeOver{BackupRepositories: []agentprotocol.OfferedBackupRepository{own}, Workspaces: []agentprotocol.OfferedWorkspace{offered("alpha", backs, selects("read"))}},
			want:   []string{nothing, "repository backups: Backups at " + ownURL + ", credential own", "repository here: Here at https://git.example.invalid/here.git, credential ", strings.Replace(strings.Replace(bare, "[] at 4", "[chosen here] at 9", 1), "backups ,", "backups here,", 1)},
			report: "repositories Backups; kept backup-repository Here: Workspace alpha was here already and keeps it. This host had Backups.",
		},
		"a workspace that was found here, by a controller that had lost its data": {
			has:    []func(*store.Tx) error{func(tx *store.Tx) error { return tx.AddFoundWorkspace("alpha", "site-b", idOf("brought alpha")) }},
			offer:  agentprotocol.TakeOver{BackupRepositories: []agentprotocol.OfferedBackupRepository{own}, Workspaces: []agentprotocol.OfferedWorkspace{offered("alpha", backs)}},
			want:   []string{nothing, "repository backups: Backups at " + ownURL + ", credential own", strings.Replace(bare, "[] at 4", "[] at 0", 1)},
			report: "repositories Backups; kept backup-repository No backup repository: Workspace alpha was here already and keeps it. This host had Backups.",
		},
		"a workspace of a name that the host had here as another": {
			has: []func(*store.Tx) error{changed, backsUpTo(store.BackupRepository{Name: "Here", URL: "https://git.example.invalid/here.git"}), func(tx *store.Tx) error {
				return errors.Join(tx.AddWorkspace("alpha", "site-b"), tx.SetWorkspaceBackupRepository("alpha", "here"), tx.SetNamed("alpha", "workspaces/old", map[string]string{"team": "old"}))
			}},
			offer:  agentprotocol.TakeOver{BackupRepositories: []agentprotocol.OfferedBackupRepository{own}, Workspaces: []agentprotocol.OfferedWorkspace{offered("alpha", backs, selects("read"))}},
			want:   []string{here, "repository backups: Backups at " + ownURL + ", credential own", "repository here: Here at https://git.example.invalid/here.git, credential ", strings.Replace(strings.Replace(bare, "[] at 4", "[here read] at 5", 1), "backups ,", "backups backups,", 1)},
			report: "replaced alpha; repositories Backups",
		},
	} {
		t.Run(name, func(t *testing.T) {
			amongPeers(t, func(r *rig) {
				if err := errors.Join(r.data.AddHost(r.Context(), "site-b"), r.data.AddHost(r.Context(), "site-c")); err != nil {
					r.Fatal(err)
				}
				for _, has := range c.has {
					if err := r.data.Update(r.Context(), has); err != nil {
						r.Fatal(err)
					}
				}
				if strings.Contains(name, "removed one had") {
					if err := r.data.RemoveBackupRepository(r.Context(), "backups"); err != nil {
						r.Fatal(err)
					}
				}
				o := r.joins("site-b", c.offer)
				answer, now := o.taken(), o.takeover()
				if got, want := everything(r), strings.Join(c.want, "\n"); got != want {
					r.Errorf("the data have\n%s\nnot\n%s", got, want)
				}
				if got := inWords(*now.Report); got != c.report {
					r.Errorf("the report says\n%s\nnot\n%s", got, c.report)
				}
				var kept []string
				for _, k := range answer.Kept {
					kept = append(kept, fmt.Sprintf("kept %s %s: %s", k.Kind, k.Name, k.Message))
				}
				if !slices.Equal(answer.Workspaces, now.Report.Workspaces) || len(answer.NameTaken) != 0 || !strings.HasSuffix(c.report, strings.Join(kept, "; ")) {
					r.Errorf("the agent hears %+v", answer)
				}
				// The host has the assignments of what was taken, and of nothing else.
				var assigned []string
				for _, a := range o.assigned.Assignments {
					assigned = append(assigned, a.Workspace+" "+a.WorkspaceID)
				}
				var has []string
				for _, name := range now.Report.Workspaces {
					has = append(has, name+" "+idOf("brought "+name))
				}
				if !slices.Equal(assigned, has) {
					r.Errorf("the host has the assignments %v, not %v", assigned, has)
				}
			})
		})
	}
}

// inWords is what a report says beside the workspaces.
func inWords(r store.TakeoverReport) string {
	var out []string
	for of, names := range map[string][]string{"0unfinished": r.Unfinished, "1replaced": r.Replaced, "2templates": r.Templates, "3repositories": r.BackupRepositories} {
		if len(names) > 0 {
			out = append(out, of+" "+strings.Join(names, ", "))
		}
	}
	slices.Sort(out)
	for i := range out {
		out[i] = out[i][1:]
	}
	if r.PolicySettings {
		out = append(out, "settings")
	}
	for _, k := range r.Kept {
		out = append(out, fmt.Sprintf("kept %s %s: %s", k.Kind, k.Name, k.Message))
	}
	return strings.Join(out, "; ")
}

// waits checks what an offer waits for, and that nothing of it was taken.
func (o *offerer) waits(names string, lacks string, problem string) {
	o.Helper()
	if a := o.answered(); a != nil {
		o.Fatalf("the offer is answered with %+v", a)
	}
	now := o.takeover()
	if now == nil || now.Report != nil {
		o.Fatalf("the offer does not wait: %+v", now)
	}
	var taken, without []string
	for _, n := range now.NameTaken {
		taken = append(taken, n.Name+" on "+n.Host)
	}
	for _, l := range now.Lacks {
		without = append(without, l.Kind+" "+l.Name)
	}
	if strings.Join(taken, ", ") != names || strings.Join(without, ", ") != lacks || now.Problem != problem {
		o.Fatalf("the offer waits for the names %q, the credentials of %q and %q, not for %q, %q and %q", taken, without, now.Problem, names, lacks, problem)
	}
	if o.assigned.Revision != 0 {
		o.Errorf("the host is sent %s", text(o.assigned))
	}
	hosts, _, err := o.hosts.Enrolled(o.Context())
	if err != nil {
		o.Fatal(err)
	}
	for _, h := range hosts {
		if h.Name == o.network.Name && (len(h.Workspaces) != 0 || len(h.NamesTaken) != 0) {
			o.Errorf("the host has the workspaces %v already, and of %v the names are taken", h.Workspaces, h.NamesTaken)
		}
	}
}

func (o *offerer) confirms(names ...string) {
	o.Helper()
	if err := o.hosts.ConfirmTakeover(o.Context(), o.network.Name, o.offer.OfferID, names); err != nil {
		o.Fatal(err)
	}
	synctest.Wait()
}

func (r *rig) changes(change func(*store.Tx) error) {
	r.Helper()
	if err := r.data.Update(r.Context(), change); err != nil {
		r.Fatal(err)
	}
	synctest.Wait()
}

// on gives another host workspaces.
func (r *rig) on(host string, names ...string) {
	r.Helper()
	if err := r.data.AddHost(r.Context(), host); err != nil {
		r.Fatal(err)
	}
	r.changes(func(tx *store.Tx) error {
		for _, name := range names {
			if err := tx.AddWorkspace(name, host); err != nil {
				return err
			}
		}
		return nil
	})
}

// TestAnOfferWaitsForAManagerWhenANameIsTaken has other hosts have names that an install brings,
// and lets it through in each way that there is: with a confirmation of all of them, and when the
// names are free again.
func TestAnOfferWaitsForAManagerWhenANameIsTaken(t *testing.T) {
	brings := agentprotocol.TakeOver{Workspaces: []agentprotocol.OfferedWorkspace{offered("alpha"), offered("beta"), offered("gamma")}}
	t.Run("a manager confirms", func(t *testing.T) {
		amongPeers(t, func(r *rig) {
			r.on("site-c", "alpha")
			o := r.joins("site-b", brings)
			o.waits("alpha on site-c", "", "")
			// Another create takes a name before the manager confirms what they have read.
			r.on("site-d")
			r.changes(func(tx *store.Tx) error {
				return tx.BeginCreate(store.Create{Workspace: "beta", Host: "site-d", Job: "job", Process: "process"}, "", "")
			})
			var changed *controller.TakeoverChangedError
			if err := o.hosts.ConfirmTakeover(r.Context(), "site-b", o.offer.OfferID, []string{"alpha"}); !errors.As(err, &changed) || len(changed.Names) != 1 || changed.Names[0] != (store.TakenName{Name: "beta", Host: "site-d"}) {
				r.Fatalf("the confirmation of what is not so any more gives %v", err)
			}
			o.waits("alpha on site-c, beta on site-d", "", "")
			o.confirms("alpha", "beta")
			if got := o.taken(); !slices.Equal(got.Workspaces, []string{"gamma"}) || !slices.Equal(got.NameTaken, []string{"alpha", "beta"}) {
				r.Errorf("the agent hears %+v", got)
			}
			for name, on := range map[string]string{"alpha": "site-c", "beta": "site-d", "gamma": "site-b"} {
				if host, err := r.data.Host(r.Context(), name); err != nil || host != on {
					r.Errorf("%s is on %q, %v", name, host, err)
				}
			}
			// The host shows its folders with these names once it says what it has.
			if err := o.session.Send(r.Context(), agentprotocol.Inventory{Host: o.hello.Host, Workspaces: []agentprotocol.ReportedWorkspace{
				{Workspace: "alpha", State: agentprotocol.StateRunning}, {Workspace: "beta", State: agentprotocol.StateRunning}, {Workspace: "gamma", State: agentprotocol.StateRunning}}}); err != nil {
				r.Fatal(err)
			}
			synctest.Wait()
			hosts, _, err := r.hosts.Enrolled(r.Context())
			if err != nil || !slices.Equal(hosts[0].NamesTaken, []string{"alpha", "beta"}) || !slices.Equal(hosts[0].Workspaces, []string{"gamma"}) {
				r.Errorf("the host is %+v, %v", hosts, err)
			}
		})
	})
	t.Run("a name is taken after the confirmation", func(t *testing.T) {
		amongPeers(t, func(r *rig) {
			r.on("site-c", "alpha")
			r.changes(registers(store.Template{Name: "Kit", Address: "gh:example-org/kit", Source: kitSource, Credential: store.Credential{App: "lacking"}, CurrentVersion: "1.0.0", CurrentTag: "1.0.0"}))
			with := brings
			with.Templates = []agentprotocol.OfferedTemplate{kit()}
			o := r.joins("site-b", with)
			o.confirms("alpha")
			o.waits("alpha on site-c", "template Kit", "")
			r.on("site-c", "beta")
			if _, err := r.data.SetTemplateCredential(r.Context(), "kit", store.Credential{App: "own"}, nil, time.Now()); err != nil {
				r.Fatal(err)
			}
			// Nobody has left that name to the other host.
			o.waits("alpha on site-c, beta on site-c", "", "")
			o.confirms("alpha", "beta")
			o.taken()
		})
	})
	t.Run("the names are free again", func(t *testing.T) {
		amongPeers(t, func(r *rig) {
			r.on("site-c", "alpha")
			o := r.joins("site-b", brings)
			o.waits("alpha on site-c", "", "")
			r.changes(func(tx *store.Tx) error { return tx.RemoveWorkspace("alpha") })
			if got := o.taken(); len(got.Workspaces) != 3 || len(got.NameTaken) != 0 {
				r.Errorf("the agent hears %+v", got)
			}
		})
	})
	t.Run("the name is only an unfinished create's", func(t *testing.T) {
		amongPeers(t, func(r *rig) {
			r.on("site-c", "alpha")
			o := r.joins("site-b", agentprotocol.TakeOver{Workspaces: []agentprotocol.OfferedWorkspace{offered("alpha", func(w *agentprotocol.OfferedWorkspace) { w.Assignment.Role = agentprotocol.RoleCreating })}})
			o.taken()
		})
	})
}

// TestAnOfferWaitsForACredential has a registration here use a credential that the host does not
// offer, or of which it cannot say whether it does.
func TestAnOfferWaitsForACredential(t *testing.T) {
	template := func(of store.Credential) store.Template {
		return store.Template{Name: "Kit", Address: "gh:example-org/kit", Source: kitSource, Credential: of, CurrentVersion: "1.0.0", CurrentTag: "1.0.0"}
	}
	app, other := store.Credential{App: "lacking"}, "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	brings := agentprotocol.TakeOver{Templates: []agentprotocol.OfferedTemplate{kit()}, BackupRepositories: []agentprotocol.OfferedBackupRepository{{ID: "own", Name: "Own", URL: ownURL}}}
	silent := "cannot reach the agent's socket"
	for name, c := range map[string]struct {
		has     func(*store.Tx) error
		offers  func(*agentprotocol.CredentialsResult)
		lacks   string
		problem string
		then    func(r *rig, o *offerer)
	}{
		"the registration gets one that both offer": {registers(template(app)), nil, "template Kit", "", func(r *rig, _ *offerer) {
			if _, err := r.data.SetTemplateCredential(r.Context(), "kit", store.Credential{App: "OWN"}, nil, time.Now()); err != nil {
				r.Fatal(err)
			}
		}},
		"the backup repository does": {backsUpTo(store.BackupRepository{Name: "Shared", URL: ownURL, Credential: store.Credential{Key: other}}), nil, "backup-repository Shared", "", func(r *rig, _ *offerer) {
			if _, err := r.data.SetBackupRepositoryCredential(r.Context(), "shared", ownURL, store.Credential{Key: ownKey}); err != nil {
				r.Fatal(err)
			}
		}},
		"an operator gives the host the key": {backsUpTo(store.BackupRepository{Name: "Shared", URL: ownURL, Credential: store.Credential{Key: other}}), nil, "backup-repository Shared", "", func(_ *rig, o *offerer) {
			o.gives(func(of *agentprotocol.CredentialsResult) {
				of.SSHKeys = append(of.SSHKeys, agentprotocol.SSHKeyChoice{Name: "new", PublicKey: other})
			})
			time.Sleep(31 * time.Second)
		}},
		"the host cannot list its keys": {backsUpTo(store.BackupRepository{Name: "Shared", URL: ownURL, Credential: store.Credential{Key: ownKey}}), func(o *agentprotocol.CredentialsResult) { o.SSHKeys, o.SSHAgent = nil, &silent }, "",
			"the host could not list its SSH keys: " + silent, func(_ *rig, o *offerer) {
				o.gives(func(of *agentprotocol.CredentialsResult) {
					of.SSHKeys, of.SSHAgent = []agentprotocol.SSHKeyChoice{{PublicKey: ownKey}}, nil
				})
				time.Sleep(31 * time.Second)
			}},
		"an App is known without the keys": {registers(template(app)), func(o *agentprotocol.CredentialsResult) { o.SSHKeys, o.SSHAgent = nil, &silent }, "template Kit", "", func(_ *rig, o *offerer) {
			o.gives(func(of *agentprotocol.CredentialsResult) {
				of.GitHubApps = append(of.GitHubApps, agentprotocol.GitHubAppChoice{Name: "lacking"})
			})
			time.Sleep(31 * time.Second)
		}},
		"the registration goes": {registers(template(app)), nil, "template Kit", "", func(r *rig, _ *offerer) {
			if err := r.data.RemoveTemplate(r.Context(), "kit"); err != nil {
				r.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			amongPeers(t, func(r *rig) {
				r.changes(c.has)
				var offers []func(*agentprotocol.CredentialsResult)
				if c.offers != nil {
					offers = append(offers, c.offers)
				}
				o := r.joins("site-b", brings, offers...)
				o.waits("", c.lacks, c.problem)
				// It goes on waiting, and is written once.
				before := len(o.network.Sent(agentprotocol.Agent, "take-over"))
				time.Sleep(10 * time.Minute)
				o.waits("", c.lacks, c.problem)
				if sent := len(o.network.Sent(agentprotocol.Agent, "take-over")); sent != before {
					r.Errorf("the agent makes its offer %d times", sent-before)
				}
				c.then(r, o)
				o.taken()
			})
		})
	}
	for name, mute := range map[string]bool{"one that its URL chooses is not looked for": false, "nor does it matter what the host cannot say": true} {
		t.Run(name, func(t *testing.T) {
			amongPeers(t, func(r *rig) {
				r.mute = mute
				r.changes(registers(template(store.Credential{})))
				r.joins("site-b", brings).taken()
			})
		})
	}
}

// TestAHostThatWaitsIsLeftAlone has the host of an offer that waits say what it has, and a manager
// ask for something there. Nothing of it is found, no command goes there, and its jobs are shown.
func TestAHostThatWaitsIsLeftAlone(t *testing.T) {
	amongPeers(t, func(r *rig) {
		r.on("site-c", "alpha")
		// The host has a workspace here already, whose policies wait for it.
		r.on("site-b", "known")
		o := r.joins("site-b", agentprotocol.TakeOver{Workspaces: []agentprotocol.OfferedWorkspace{offered("alpha"), offered("beta")}})
		asks := func(what string, ask func(context.Context) error) {
			r.Helper()
			// One that is sent waits for its answer.
			ctx, stop := context.WithTimeout(r.Context(), time.Minute)
			defer stop()
			var refusal *agentprotocol.Error
			if err := ask(ctx); !errors.As(err, &refusal) || refusal.Kind != controller.KindTakeoverWaiting {
				r.Errorf("a %s gives %v", what, err)
			}
		}
		refused := func(command controller.Command) {
			r.Helper()
			asks(command.Operation+" of "+command.Workspace, func(ctx context.Context) error {
				_, err := r.hosts.Start(ctx, command)
				return err
			})
		}
		prepared := false
		refused(controller.Command{Workspace: "fresh", Operation: agentprotocol.OperationCreate, Host: "site-b", Prepare: func(*store.Tx, store.Create) (agentprotocol.Parameters, error) {
			prepared = true
			return agentprotocol.NoParameters{}, nil
		}})
		refused(controller.Command{Workspace: "known", Operation: agentprotocol.OperationStart})
		asks("pairing token of known", func(ctx context.Context) error {
			_, err := r.hosts.PairingToken(ctx, "known")
			return err
		})
		if prepared {
			r.Error("something is stored for a command that nobody sends")
		}
		// Policies are queued, as for a host that is away, and whoever saves them does not wait.
		ctx, stop := context.WithTimeout(r.Context(), time.Minute)
		defer stop()
		if job, err := r.hosts.ApplyPolicies(ctx, "known"); job != nil || err != nil {
			r.Errorf("the policies are decided: %v, %v", job, err)
		}
		o.idle()

		// What it says of its folders is not recorded, an inventory and a report.
		has := []agentprotocol.ReportedWorkspace{{Workspace: "beta", State: agentprotocol.StateRunning}, {Workspace: "stray", State: agentprotocol.StateRunning}}
		if err := errors.Join(o.session.Send(r.Context(), agentprotocol.Inventory{Host: o.hello.Host, Workspaces: has}), o.session.Send(r.Context(), agentprotocol.WorkspaceReport{Report: has[1]})); err != nil {
			r.Fatal(err)
		}
		synctest.Wait()
		for _, name := range []string{"beta", "stray"} {
			if r.exists(name) {
				r.Errorf("%s is found before the host was taken over", name)
			}
		}
		if !r.exists("known") {
			r.Error("a workspace is taken for gone")
		}
		time.Sleep(time.Hour)
		if o.assigned.Revision != 0 {
			r.Errorf("it is sent assignments: %s", text(o.assigned))
		}

		o.confirms("alpha")
		o.taken()
		if len(o.assigned.Assignments) != 2 {
			r.Errorf("it is sent %s", text(o.assigned))
		}
		// The policies that waited go there now, and so does a manager's command.
		if command, a := next[agentprotocol.StartJob](o.peer); command.Operation != agentprotocol.OperationApplyPolicies || command.Assignment.Workspace != "known" {
			r.Errorf("it is asked for %+v", command)
		} else {
			a.with(agentprotocol.StartJobResult{JobID: command.JobID}, nil)
			o.tells(command.JobID, "known", "apply-policies", 1, "state", running)
			synctest.Wait()
		}
		if err := o.session.Send(r.Context(), agentprotocol.Inventory{Host: o.hello.Host, Workspaces: has}); err != nil {
			r.Fatal(err)
		}
		synctest.Wait()
		if !r.exists("stray") {
			r.Error("a folder that the install did not bring is not found")
		}
	})
}

// TestAManagerSeesTheJobsOfAHostThatWaits has the host of an offer that waits commit two workspaces,
// one of which has the name of another host's. Both are in the list, for that host, and a backup
// that fails raises its alert. Neither is a job of the other host's workspace, whose policies wait for
// that one alone. The jobs that begin before the host hears that it was taken over are shown to their
// end, and later ones of a name that is not the host's are not.
func TestAManagerSeesTheJobsOfAHostThatWaits(t *testing.T) {
	amongPeers(t, func(r *rig) {
		r.on("site-c", "alpha")
		o := r.joins("site-b", agentprotocol.TakeOver{Workspaces: []agentprotocol.OfferedWorkspace{offered("alpha"), offered("beta")}})
		shown := func(job string) jobs.Snapshot {
			r.Helper()
			for _, snap := range r.hosts.List() {
				if snap.JobID == job {
					return snap
				}
			}
			return jobs.Snapshot{}
		}
		var alerts []string
		for _, name := range []string{"alpha", "beta"} {
			job := agentprotocol.NewID()
			o.tells(job, name, "commit", 1, "state", running)
			if got := shown(job); got.Host != "site-b" || got.Workspace != name || got.State != jobs.Running {
				r.Errorf("the commit of %s is listed as %+v", name, got)
			}
			if active, ok := r.hosts.Active("site-c", name); ok {
				r.Errorf("the workspace %s of the other host has the job %+v", name, active)
			}
			o.tells(job, name, "commit", 2, "result", result("failed", "backup-failed"))
			if got := shown(job); got.State != jobs.Failed {
				r.Errorf("the commit of %s ends as %+v", name, got)
			}
			alerts = append(alerts, "failed commit "+name+" backup-failed")
			if got := r.alerts(); !slices.Equal(got, alerts) {
				r.Errorf("the alerts are %q", got)
			}
		}
		// A host begins no job but a commit by itself.
		for _, operation := range []string{"upgrade", "create", "apply-policies"} {
			job := agentprotocol.NewID()
			o.tells(job, "alpha", operation, 1, "state", running)
			if got := shown(job); got.JobID != "" {
				r.Errorf("a host speaks for the workspace of another one: %+v", got)
			}
		}

		runs, begins := agentprotocol.NewID(), agentprotocol.NewID()
		o.tells(runs, "alpha", "commit", 1, "state", running)
		o.confirms("alpha")
		o.taken()
		// The host has not stored the answer yet as the second one begins.
		o.tells(begins, "alpha", "commit", 1, "state", running)
		for _, job := range []string{runs, begins} {
			o.tells(job, "alpha", "commit", 2, "result", result("failed", "name-taken"))
			if got := shown(job); got.Host != "site-b" || got.Error == nil || got.Error.Kind != "name-taken" {
				r.Errorf("the job that ran at the answer is listed as %+v", got)
			}
		}
		o.hello.Takeover = nil
		o.returns()
		later := agentprotocol.NewID()
		o.tells(later, "alpha", "commit", 1, "state", running)
		if got := shown(later); got.JobID != "" {
			r.Errorf("a host speaks for the workspace of another one: %+v", got)
		}
	})
}

// TestPoliciesThatLostTheirRootAreNotThoseOfAnotherHost has a job apply the policies of a workspace,
// the name go to another host, and the job end because the workspace root went. The policies would be
// applied again then, but the workspace of the name is another one by now.
func TestPoliciesThatLostTheirRootAreNotThoseOfAnotherHost(t *testing.T) {
	for name, moves := range map[string]bool{"the name goes to another host": true, "the workspace stays": false} {
		t.Run(name, func(t *testing.T) {
			amongPeers(t, func(r *rig) {
				r.on("site-b", "alpha")
				had, has := r.peerOn("site-b"), r.peerOn("site-c")
				job := agentprotocol.NewID()
				had.tells(job, "alpha", "apply-policies", 1, "state", running)
				if moves {
					r.changes(func(tx *store.Tx) error {
						return errors.Join(tx.RemoveWorkspace("alpha"), tx.AddWorkspace("alpha", "site-c"))
					})
				}
				had.tells(job, "alpha", "apply-policies", 2, "result", result("failed", workspace.KindUnusable))
				has.idle()
				if moves {
					had.idle()
				} else if again, _ := next[agentprotocol.StartJob](had); again.Operation != agentprotocol.OperationApplyPolicies {
					r.Errorf("the host is asked for %+v", again)
				}
			})
		})
	}
}

// TestAnOfferIsTakenOnce loses the answer in each way that it can be lost. The host hears the same
// each time, and what managers do here since is not undone.
func TestAnOfferIsTakenOnce(t *testing.T) {
	brings := agentprotocol.TakeOver{Templates: []agentprotocol.OfferedTemplate{kit()}, BackupRepositories: []agentprotocol.OfferedBackupRepository{{ID: "own", Name: "Own", URL: ownURL}},
		PolicySettings: requires(`"base"`, 7), Workspaces: []agentprotocol.OfferedWorkspace{offered("alpha"), offered("beta")}}
	for name, lose := range map[string]func(r *rig, o *offerer){
		"the connection goes": func(_ *rig, o *offerer) {
			o.network.Restore()
			o.makes()
		},
		"the controller stops after it": func(r *rig, o *offerer) {
			r.stopController()
			r.startController()
			o.network.Reach(r.hosts)
			o.network.Restore()
			o.makes()
		},
		"the agent restarts": func(_ *rig, o *offerer) {
			o.hello.ProcessID = agentprotocol.NewID()
			o.network.Restore()
			o.makes()
		},
	} {
		t.Run(name, func(t *testing.T) {
			amongPeers(t, func(r *rig) {
				r.on("site-c", "alpha")
				o := r.joins("site-b", brings)
				o.waits("alpha on site-c", "", "")
				o.network.Lose(agentprotocol.Controller, `"take-over"`)
				if err := r.hosts.ConfirmTakeover(r.Context(), "site-b", o.offer.OfferID, []string{"alpha"}); err != nil {
					r.Fatal(err)
				}
				if a, lost := o.answered().(error); !lost {
					r.Fatalf("the agent hears %v", a)
				}
				first := o.takeover()
				if first == nil || first.Report == nil {
					r.Fatal("the offer was not taken")
				}
				// What happens before the agent asks again: a manager renames and removes something.
				edited := "Edited"
				if _, err := r.data.EditTemplate(r.Context(), "kit", &edited, nil); err != nil {
					r.Fatal(err)
				}
				if err := r.data.RemoveBackupRepository(r.Context(), "own"); err != nil {
					r.Fatal(err)
				}
				r.changes(func(tx *store.Tx) error { return tx.RemoveWorkspace("alpha") })
				was := everything(r)
				lose(r, o)
				for range 2 {
					answer := o.taken()
					if !slices.Equal(answer.Workspaces, []string{"beta"}) || !slices.Equal(answer.NameTaken, []string{"alpha"}) || len(answer.Kept) != 1 {
						r.Errorf("the agent hears %+v", answer)
					}
					if now := o.takeover(); !now.At.Equal(first.At) || now.Offer != first.Offer {
						r.Errorf("it was taken again: %+v", now)
					}
					if got := everything(r); got != was {
						r.Errorf("the data have\n%s\nnot\n%s", got, was)
					}
					// And once more in the same session.
					o.asks()
				}
			})
		})
	}
	t.Run("the controller stops before it", func(t *testing.T) {
		amongPeers(t, func(r *rig) {
			r.on("site-c", "alpha")
			o := r.joins("site-b", brings)
			o.waits("alpha on site-c", "", "")
			o.cut()
			o.answered()
			// The confirmation is there also when the host is not, and outlives the controller.
			o.confirms("alpha")
			if now := o.takeover(); now.Report != nil || !now.IsConfirmed {
				r.Errorf("the offer of a host that is away is %+v", now)
			}
			r.stopController()
			r.startController()
			o.network.Reach(r.hosts)
			o.network.Restore()
			o.makes()
			if got := o.taken(); !slices.Equal(got.Workspaces, []string{"beta"}) {
				r.Errorf("the agent hears %+v", got)
			}
		})
	})
}

// TestAnOfferGoesWithItsHost removes the host of an offer that waits, has another agent replace
// it, and has the install go back to being its own.
func TestAnOfferGoesWithItsHost(t *testing.T) {
	brings := agentprotocol.TakeOver{Workspaces: []agentprotocol.OfferedWorkspace{offered("alpha"), offered("beta")}}
	for name, goes := range map[string]func(r *rig, o *offerer){
		"the host is removed": func(r *rig, o *offerer) {
			if err := r.hosts.RemoveHost(r.Context(), "site-b"); err != nil {
				r.Fatal(err)
			}
			if err := r.hosts.ConfirmTakeover(r.Context(), "site-b", o.offer.OfferID, []string{"alpha"}); !errors.Is(err, controller.ErrUnknownHost) {
				r.Errorf("a confirmation for a host that is not there gives %v", err)
			}
			if err := r.data.AddHost(r.Context(), "site-b"); err != nil {
				r.Fatal(err)
			}
		},
		"another agent takes its place": func(_ *rig, o *offerer) {
			o.hello.Takeover, o.hello.ProcessID = nil, agentprotocol.NewID()
			o.returns()
		},
	} {
		t.Run(name, func(t *testing.T) {
			amongPeers(t, func(r *rig) {
				r.on("site-c", "alpha")
				o := r.joins("site-b", brings)
				o.waits("alpha on site-c", "", "")
				goes(r, o)
				if a, ended := o.answered().(error); !ended {
					r.Errorf("the agent hears %+v", a)
				}
				if now := o.takeover(); now != nil {
					r.Errorf("the offer is still shown: %+v", now)
				}
				if err := r.hosts.ConfirmTakeover(r.Context(), "site-b", o.offer.OfferID, []string{"alpha"}); !errors.Is(err, controller.ErrUnknownOffer) {
					r.Errorf("it can be confirmed: %v", err)
				}
				if r.exists("beta") {
					r.Error("something of it was taken")
				}
				// When the install makes it again, a manager is asked again.
				o.hello.Takeover = &o.offer.OfferID
				o.assigned = agentprotocol.Assign{}
				o.makes()
				o.waits("alpha on site-c", "", "")
				o.confirms("alpha")
				o.taken()
				// The report stays with the host.
				o.hello.Takeover = nil
				o.returns()
				if now := o.takeover(); now == nil || now.Report == nil {
					r.Errorf("the report is gone: %+v", now)
				}
			})
		})
	}
}

// TestAnOfferOfAHostWithAnotherNameWaits has the answer to an offer lost, and the agent dial with
// another name then. To the controller that is another host, whose folders all have names that are
// taken. The offer waits, so the agent goes on with what it has, and nobody loses backups unseen.
func TestAnOfferOfAHostWithAnotherNameWaits(t *testing.T) {
	amongPeers(t, func(r *rig) {
		brings := agentprotocol.TakeOver{OfferID: agentprotocol.NewID(), Workspaces: []agentprotocol.OfferedWorkspace{offered("alpha"), offered("beta")}}
		r.joins("site-b", brings).taken()
		o := r.joins("site-e", brings)
		o.waits("alpha on site-b, beta on site-b", "", "")
	})
}

// TestWhatWasOfTheWorkspaceBeforeEndsWithIt has a host bring a workspace of a name that it had
// here as another. What managers and jobs had of that one is over: a job that ran, a command that
// was on its way, a create, its selection and a repository that a job wants recorded. The
// console of what ran stays.
func TestWhatWasOfTheWorkspaceBeforeEndsWithIt(t *testing.T) {
	amongPeers(t, func(r *rig) {
		p := r.peerOn("site-b")
		r.on("site-b", "alpha", "beta")
		if _, err := r.data.SaveSelection(r.Context(), "alpha", []string{"old"}, 0, []string{"old"}); err != nil {
			r.Fatal(err)
		}
		var old string
		r.changes(func(tx *store.Tx) (err error) {
			if err := tx.BeginCreate(store.Create{Workspace: "gamma", Host: "site-b", Job: "job", Process: p.hello.ProcessID}, "", ""); err != nil {
				return err
			}
			old, err = tx.WorkspaceID("alpha")
			return err
		})
		ran := agentprotocol.NewID()
		p.tells(ran, "alpha", "upgrade", 1, "state", running)
		p.tells(ran, "alpha", "upgrade", 2, "log", line)
		sent := make(chan error, 1)
		go func() {
			_, err := r.hosts.Start(r.Context(), controller.Command{Workspace: "beta", Operation: agentprotocol.OperationStop})
			sent <- err
		}()
		_, _ = next[agentprotocol.StartJob](p)
		p.cut()

		o := r.joins("site-b", agentprotocol.TakeOver{Workspaces: []agentprotocol.OfferedWorkspace{offered("alpha"), offered("beta"), offered("gamma")}})
		o.taken()
		if now := o.takeover(); !slices.Equal(now.Report.Replaced, []string{"alpha", "beta", "gamma"}) {
			r.Errorf("the report is %+v", now.Report)
		}
		if err := <-sent; err != nil {
			r.Errorf("whoever sent the command hears %v", err)
		}
		for _, name := range []string{"alpha", "beta", "gamma"} {
			if job, ok := r.hosts.Active("site-b", name); ok {
				r.Errorf("%s has the job %+v", name, job)
			}
			r.changes(func(tx *store.Tx) error {
				id, err := tx.WorkspaceID(name)
				if _, creating, _ := tx.Creating(name); err != nil || creating || id != idOf("brought "+name) {
					r.Errorf("%s is %s, and is being created: %t, %v", name, id, creating, err)
				}
				if s, err := tx.Selection(name); err != nil || len(s.Policies) != 0 || s.Revision != 4 {
					r.Errorf("the selection of %s is %+v, %v", name, s, err)
				}
				return nil
			})
		}
		job, ok := r.hosts.Get(ran)
		if !ok {
			r.Fatal("the console of the job is gone")
		}
		if snap := job.Snapshot(); snap.Error == nil || snap.Error.Kind != controller.KindAgentRestarted || snap.LastEventID != 3 {
			r.Errorf("the job is %+v", snap)
		}
		if _, err := r.data.RegisterBackupRepository(r.Context(), store.BackupRepository{Name: "Own", URL: ownURL}); err != nil {
			r.Fatal(err)
		}
		var refusal *agentprotocol.Error
		if _, err := o.records(agentprotocol.RecordBackupRepository{JobID: ran, Workspace: "alpha", WorkspaceID: old, RepositoryID: "own", URL: ownURL}); !errors.As(err, &refusal) || refusal.Kind != "workspace-not-found" {
			r.Errorf("a record for the workspace that went gives %v", err)
		}
	})
}

// TestAConfirmationIsOfOneOffer has a manager confirm an offer that waits for something else too, and
// the install make another one, as after a return to its earlier release. A manager is asked again.
func TestAConfirmationIsOfOneOffer(t *testing.T) {
	amongPeers(t, func(r *rig) {
		r.on("site-c", "alpha")
		r.changes(registers(store.Template{Name: "Kit", Address: "gh:example-org/kit", Source: kitSource, Credential: store.Credential{App: "lacking"}, CurrentVersion: "1.0.0", CurrentTag: "1.0.0"}))
		o := r.joins("site-b", agentprotocol.TakeOver{Templates: []agentprotocol.OfferedTemplate{kit()}, Workspaces: []agentprotocol.OfferedWorkspace{offered("alpha")}})
		o.confirms("alpha")
		if now := o.takeover(); now == nil || !now.IsConfirmed {
			r.Fatalf("it is not confirmed: %+v", now)
		}
		o.offer.OfferID = agentprotocol.NewID()
		o.makes()
		if now := o.takeover(); now == nil || now.IsConfirmed || now.Offer != o.offer.OfferID {
			r.Errorf("another offer is confirmed: %+v", now)
		}
	})
}

// TestWhatIsACopy has each thing that a host and the data can have of a name.
func TestWhatIsACopy(t *testing.T) {
	for name, c := range map[string]struct {
		state, on string
		is        bool
	}{
		"a folder whose name another host has": {store.StateRunning, "site-c", true},
		"without a container":                  {store.StateNoContainer, "site-c", true},
		"its folder is gone":                   {store.StateNoFolder, "site-c", false},
		"the host has nothing of it":           {"", "site-c", false},
		"it is the host's own workspace":       {store.StateRunning, "site-b", false},
		"nobody has the name":                  {store.StateRunning, "", false},
	} {
		t.Run(name, func(t *testing.T) {
			amongPeers(t, func(r *rig) {
				if err := errors.Join(r.data.AddHost(r.Context(), "site-b"), r.data.AddHost(r.Context(), "site-c")); err != nil {
					r.Fatal(err)
				}
				r.changes(func(tx *store.Tx) error {
					if c.state != "" {
						if err := tx.SetReport("site-b", "alpha", store.Report{State: c.state}); err != nil {
							return err
						}
					}
					if c.on != "" {
						return tx.AddWorkspace("alpha", c.on)
					}
					return nil
				})
				r.changes(func(tx *store.Tx) error {
					id, err := tx.WorkspaceID("alpha")
					if err != nil {
						return err
					}
					holder, _, err := controller.Copy(tx, "site-b", "alpha")
					var refusal *agentprotocol.Error
					if c.is != (err == nil) || c.is && holder != id || !c.is && (!errors.As(err, &refusal) || refusal.Kind != controller.KindUnknownCopy) {
						r.Errorf("it is of %q, %v, and %q has the name", holder, err, id)
					}
					return nil
				})
			})
		})
	}
}

// removal asks for the removal of the folder alpha of a host.
func (r *rig) removal(host string) (hears chan error) {
	hears = make(chan error, 1)
	go func() {
		_, err := r.hosts.Start(r.Context(), controller.Command{Workspace: "alpha", Host: host, Operation: agentprotocol.OperationRemoveCopy, Prepare: func(tx *store.Tx, asked store.Create) (agentprotocol.Parameters, error) {
			_, volumes, err := controller.Copy(tx, asked.Host, "alpha")
			return agentprotocol.RemoveCopyParameters{Volumes: volumes}, err
		}})
		hears <- err
	}()
	synctest.Wait()
	return hears
}

// TestARemovalIsSentOnlyWhileTheNameIsAnothers has the command to remove a folder whose name another
// host has be sent once more, because its answer was lost, after something has changed. It is sent
// only while there still is such a folder.
func TestARemovalIsSentOnlyWhileTheNameIsAnothers(t *testing.T) {
	folder := agentprotocol.ReportedWorkspace{Workspace: "alpha", State: agentprotocol.StateRunning, BoundNames: []string{}, Values: map[string]string{}}
	for name, c := range map[string]struct {
		change func(*store.Tx) error
		sent   bool
	}{
		"nothing changed": {func(*store.Tx) error { return nil }, true},
		"the other host has another": {func(tx *store.Tx) error {
			return errors.Join(tx.RemoveWorkspace("alpha"), tx.AddWorkspace("alpha", "site-c"))
		}, false},
		"nobody has the name": {func(tx *store.Tx) error { return tx.RemoveWorkspace("alpha") }, false},
		"the host has the name": {func(tx *store.Tx) error {
			return errors.Join(tx.RemoveWorkspace("alpha"), tx.AddWorkspace("alpha", "site-b"))
		}, false},
		"the host has no such folder": {func(tx *store.Tx) error { return tx.RemoveReport("site-b", "alpha") }, false},
	} {
		t.Run(name, func(t *testing.T) {
			amongPeers(t, func(r *rig) {
				r.on("site-c", "alpha")
				p := r.peerOn("site-b")
				if err := p.session.Send(r.Context(), agentprotocol.Inventory{Host: p.hello.Host, Workspaces: []agentprotocol.ReportedWorkspace{folder}}); err != nil {
					r.Fatal(err)
				}
				synctest.Wait()
				hears := r.removal("site-b")
				command, _ := next[agentprotocol.StartJob](p)
				var holder string
				r.changes(func(tx *store.Tx) (err error) { holder, err = tx.WorkspaceID("alpha"); return err })
				if a := command.Assignment; a.Workspace != "alpha" || a.WorkspaceID != holder || a.Role != agentprotocol.RoleOldCopy || a.Template != nil || a.BackupRepository != nil {
					r.Errorf("the host is told %+v", a)
				}
				p.cut()
				r.changes(c.change)
				p.returns()
				if !c.sent {
					p.idle()
					time.Sleep(time.Minute)
					select {
					case err := <-hears:
						if err == nil {
							r.Error("the removal is said to run")
						}
					default:
						r.Error("whoever asked for it still waits")
					}
					return
				}
				again, a := next[agentprotocol.StartJob](p)
				if again.JobID != command.JobID || again.Assignment.WorkspaceID != holder {
					r.Errorf("the host is told %+v", again)
				}
				a.with(agentprotocol.StartJobResult{JobID: again.JobID}, nil)
				p.tells(again.JobID, "alpha", "remove-copy", 1, "state", running)
				if err := <-hears; err != nil {
					r.Error(err)
				}
				// A controller that starts again hears of the job by its host. It is none of the
				// workspace that has the name.
				r.stopController()
				r.startController()
				p.network.Reach(r.hosts)
				p.quiet = true
				p.returns(agentprotocol.Job{JobID: again.JobID, Workspace: "alpha", Operation: "remove-copy", LastEventID: 1})
				p.tells(again.JobID, "alpha", "remove-copy", 1, "state", running)
				p.tells(again.JobID, "alpha", "remove-copy", 2, "result", result("succeeded", ""))
				synctest.Wait()
				if job, ok := r.hosts.Get(again.JobID); !ok || job.Snapshot().LastEventID != 2 {
					r.Error("the job is not shown after the controller restarted")
				}
			})
		})
	}
	t.Run("a job of the workspace that has the name is not the host's to tell", func(t *testing.T) {
		amongPeers(t, func(r *rig) {
			r.on("site-c", "alpha")
			p := r.peerOn("site-b")
			id := agentprotocol.NewID()
			p.tells(id, "alpha", "commit", 1, "state", running)
			if _, ok := r.hosts.Get(id); ok {
				r.Error("a host tells of a job on another's workspace")
			}
		})
	})
}

// TestPoliciesThatJoinAreAppliedAlsoTheSecondTime has an install join, go back, and join again while
// a manager requires another policy here. The controller has had an inventory of the host by then.
func TestPoliciesThatJoinAreAppliedAlsoTheSecondTime(t *testing.T) {
	amongPeers(t, func(r *rig) {
		brings := agentprotocol.TakeOver{Workspaces: []agentprotocol.OfferedWorkspace{offered("alpha")}}
		at := func(revision int64) agentprotocol.ReportedWorkspace {
			id := idOf("brought alpha")
			return agentprotocol.ReportedWorkspace{Workspace: "alpha", WorkspaceID: &id, State: agentprotocol.StateRunning, BoundNames: []string{"box"}, Values: map[string]string{}, AppliedRevision: &revision}
		}
		o := r.joins("site-b", brings)
		says := func() {
			r.Helper()
			if err := o.session.Send(r.Context(), agentprotocol.Inventory{Host: o.hello.Host, Workspaces: []agentprotocol.ReportedWorkspace{at(4)}}); err != nil {
				r.Fatal(err)
			}
			synctest.Wait()
		}
		o.taken()
		says()
		o.idle() // Its binding has the selection that it brought.
		r.changes(func(tx *store.Tx) error {
			return errors.Join(tx.RemoveWorkspace("alpha"), tx.TakePolicySettings(store.PolicySettings{Required: []string{"base"}, Groups: []store.PolicyGroup{}, Revision: 1}))
		})
		o.offer.OfferID = agentprotocol.NewID()
		o.makes()
		o.taken()
		says()
		if command, _ := next[agentprotocol.StartJob](o.peer); command.Operation != agentprotocol.OperationApplyPolicies || !slices.Equal(command.Assignment.Policies, []string{"base"}) {
			r.Errorf("the host is asked for %+v", command)
		}
	})
}
