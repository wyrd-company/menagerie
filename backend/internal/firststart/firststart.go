// ---
// relationships:
//   implements: [menagerie, controller-and-agents]
//   references: [menagerie-data-loss, provisioning-declaration]
// ---

// Package firststart readies the data of a process before it runs: those of the controller, of
// the agent of its host, or of both.
//
// # Both roles in one process
//
// Up to an earlier release one database held what both have now. Such a database, and a
// new one, first takes over what earlier releases keep elsewhere on the host: the
// imports, each once and in one transaction with its mark. Then it is divided. No
// transaction covers two databases, so the division has steps, in this order:
//
//	Step                                                     Database         agent.db.new  agent.db
//	copied      a copy of the database is made beside it     undivided       -             -
//	imported    its schema is raised and the imports run     undivided       -             -
//	written     the agent's part is written to agent.db.new  undivided       whole         -
//	divided     the database loses the agent's part          the controller's  whole       -
//	in place    agent.db.new is renamed to agent.db          the controller's  -           the agent's
//
// While the database is undivided it is the whole truth, and an earlier release can have
// changed it since. So a start that finds it undivided does all steps anew, whatever
// it finds beside it, and one that finds it divided does the last one when
// agent.db.new is still there. A stop at any point therefore loses nothing:
//
//	The process stops             The next start finds           and
//	before or while copying       undivided, an unfinished copy  makes the copy again
//	after the copy                undivided, the copy            keeps the copy, and goes on
//	while it imports              undivided, some marks          runs the imports without a mark
//	while it writes agent.db.new  undivided, a part of it        writes it anew
//	before the division commits   undivided, all of it           writes it anew
//	after the division            divided, agent.db.new          renames it
//	after the last step           divided, agent.db              has nothing to do
//
// An agent.db that stands beside an undivided database is of a division before an
// earlier release was started again. It is kept under another name.
//
// When one of the two databases is lost, the other keeps its part. The table says what each
// is after a start, by what the start finds. An agent.db.new is whole once the division has
// written all of it, and a part before. A database without a schema is missing.
//
//	menagerie.db  agent.db  agent.db.new  Then menagerie.db  And agent.db
//	missing       missing   missing       is new             is new
//	missing       missing   a part        is new             is new
//	missing       missing   whole         is new             is agent.db.new
//	missing       there     missing       is new             stays
//	missing       there     a part        is new             stays
//	missing       there     whole         is new             is agent.db.new
//	undivided     missing   missing       is divided         is its part
//	undivided     missing   a part        is divided         is its part
//	undivided     missing   whole         is divided         is its part
//	undivided     there     missing       is divided         is its part
//	undivided     there     a part        is divided         is its part
//	undivided     there     whole         is divided         is its part
//	divided       missing   missing       stays              is new
//	divided       missing   a part        stays              is new
//	divided       missing   whole         stays              is agent.db.new
//	divided       there     missing       stays              stays
//	divided       there     a part        stays              stays
//	divided       there     whole         stays              is agent.db.new
//
// An agent.db.new that is no database that can be read is a part too, but not beside a divided
// menagerie.db: it can be all there is of the agent's part, so the start stops, and changes
// nothing.
//
// An agent.db that was there and does not stay is kept as agent.db.replaced. A new
// menagerie.db gets the workspaces from what the agent reports, and takes over the
// configuration's workspace-repository, as at a first start. A new agent.db gets the names
// and keys from the definitions and containers of the workspaces, which the controller
// assigns to it again.
//
// The imports read the workspace folders, and what a folder that is missing had is lost for
// them. So a start that has one to run first compares the workspace root with the folders
// that the databases know, and stops, with nothing changed, when that has none of them with
// its repository and no operator has accepted it. It compares the root again after each read
// and before each import commits. The agent then knows the root by its identity, because the
// workspaces that were taken from it can be without repositories. A start with none to run goes
// on, and the agent concludes nothing from such a root either.
//
// The copy is the way back to the release that wrote the database: stop Menagerie,
// remove menagerie.db with its -wal and -shm files, give the copy its name, and start
// that release.
//
// # One role alone
//
// A process that has one role opens the database of that role. What it finds of the other one
// is of a time when it had both, and stays as it is. The table says what becomes of a start by
// what it finds. A start that stops has changed nothing of what the data say. SQLite may have put
// the log of a process that was killed into the database's file, as whenever one is opened:
//
//	menagerie.db  The controller alone  An agent alone
//	missing       makes a new one       goes on
//	undivided     stops                 hands it over
//	divided       goes on               hands it over
//
// A controller alone does not divide an earlier database, because the agent's part would be
// lost.
//
// # An install that becomes an agent
//
// An agent alone that finds the data of a controller was an install of its own. They have the
// backup repository and the policies of each workspace here, which its new controller does not
// know: its first assignments would take them from every one. So the agent hands them over. It
// divides the database first, as a start with both roles does, unless that was done. These steps
// follow, of which the controller does one:
//
//	Step         On which side   What it does                                   menagerie.db      The offer in agent.db
//	offered      the agent       stores an ID for the offer, with assignments   the controller's  open
//	taken        the controller  takes all of it, with a report, in one change  the controller's  open
//	settled      the agent       stores that the answer has come                the controller's  settled
//	put away     the agent       renames menagerie.db                           -                 settled
//	handed over  the agent       forgets the offer                              -                 -
//
// The assignments are made of the same data. The host works from them until the controller sends
// its own, so its commits and backups go on while its key waits for an approval and its offer
// for a manager. They are stored with the ID in one transaction and never again, because once
// the controller has taken the offer its own leave out each workspace whose name another host
// has: assignments that were made anew would back that folder up over the other workspace.
//
// The offer has an ID before anybody hears of it, and the controller stores the report with the
// ID in the transaction that takes it. So the same offer can be made again whenever nobody knows
// what became of it:
//
//	The process stops               The next start finds       and
//	before an ID is stored          divided, no offer          makes an offer
//	with the offer open             divided, an open offer     makes the same offer again
//	after the answer is stored      divided, a settled offer   renames menagerie.db
//	after menagerie.db is put away  missing, a settled offer   forgets the offer
//	after the last step             missing, no offer          has nothing to do
//
// The controller can stop at any point too. Before it took the offer nothing of it is there, and
// the agent makes it again. After that it answers with the report. When the answer is lost on its
// way, it is the same. A start that finds an undivided database divides it anew, whatever offer
// agent.db has: an earlier release has run since, and what it has is another offer.
//
// Three starts stop, and change nothing:
//
//	menagerie.db  agent.db       Because
//	damaged       any            what cannot be read is not what is not there
//	divided       any            it has workspaces of other hosts, which this agent cannot hand over
//	missing       an open offer  what was to be handed over is lost
//
// In the last case a copy of menagerie.db is the way out. Without one, a start without agent.db
// too goes on as the agent of a host that nobody knows: the controller finds the workspaces, and
// they have no backup repository, template or policy settings but what their bindings say.
//
// There are two ways back. menagerie.db.before-split has what the earlier release had. And
// menagerie.db.taken-over has what this release divided: under its old name, with the
// configuration of both roles, the install is its own controller again, with everything as it
// was handed over. A start with both roles forgets an offer that is open. The other controller
// keeps the host with its workspaces until it hears of them again.
//
// Without menagerie.db, an agent alone has this agent.db then:
//
//	agent.db  agent.db.new  Then agent.db
//	missing   missing       is new
//	missing   a part        is new
//	missing   whole         is agent.db.new
//	missing   damaged       stops
//	there     missing       stays
//	there     a part        stays
//	there     whole         is agent.db.new
//	there     damaged       stops
//
// A controller alone leaves the host that was its own in its data, with the mark. As long as no
// key was approved for that host, a start with both roles goes on as if nothing had happened.
// Once one was, the host has an agent of its own, and a start with both roles stops: the
// workspaces are that host's, so the agent here would commit and back up none of them. The data
// keep that it was the own host, until it is removed. It also stops for an approved host that has
// the name of this one, which is the one in agent.db, or that of Docker Engine without it.
//
// A menagerie.db that a controller alone makes has the mark of the import of the configuration's
// workspace-repository. There is nothing of an earlier release that it could take over, and what a
// later start with both roles would import into is by then what other hosts have.
package firststart

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/agentstore"
	"github.com/wyrd-company/menagerie/backend/internal/applied"
	"github.com/wyrd-company/menagerie/backend/internal/backuprepos"
	"github.com/wyrd-company/menagerie/backend/internal/controller"
	"github.com/wyrd-company/menagerie/backend/internal/devcontainer"
	"github.com/wyrd-company/menagerie/backend/internal/provisioning"
	"github.com/wyrd-company/menagerie/backend/internal/store"
	"github.com/wyrd-company/menagerie/backend/internal/workspace"
)

// The imports. Each has a mark in the data and runs at the first start whose schema has
// it, so a start that finds no database runs every one.
const (
	// markWorkspaces gives each workspace folder its workspace.
	markWorkspaces = 1
	// markProvisioned takes over the container names and Xolotl keys that a
	// host of an earlier release keeps in its retirement records, its
	// definitions and its containers.
	markProvisioned = 2
	// markApplied takes each workspace's applied version from its applied record.
	markApplied = 4
	// markSelections takes what each definition declares of its workspace's selection
	// and key. The agent finishes it with what the binding holds.
	markSelections = 5
)

// Runtime is what the imports read of the devcontainer runtime.
// *devcontainer.Runtime satisfies it.
type Runtime interface {
	Definition(folder string) (devcontainer.Definition, error)
	ContainerHolder(ctx context.Context, name string) (folder string, found bool, err error)
	ContainerNames(ctx context.Context, folder string) ([]string, error)
	// HostName is the name that Docker Engine gives its host.
	HostName(ctx context.Context) (string, error)
}

// Workspaces lists the workspace folders under the root. *workspace.Root
// satisfies it.
type Workspaces interface {
	Open() (*workspace.Opened, error)
	FolderPath(name string) (string, error)
	Path() string
}

// Options compose a Run.
type Options struct {
	// Controller and Agent are the paths of the two databases.
	Controller, Agent string
	Runtime           Runtime
	Workspaces        Workspaces
	// Records are the retirement records of an earlier release.
	Records Records
	// WyrwoodAgent is provisioning.wyrwood.agent, or "" without that section.
	WyrwoodAgent string
	// WorkspaceRepository is the configuration's workspace-repository, "" for none.
	WorkspaceRepository string
	// Logf writes one line to the start log.
	Logf func(format string, args ...any)
	// reached is called after each step of the package documentation: a test's hook, nil
	// otherwise. Its error stops the start there.
	reached func(step string) error
}

// The steps of a division.
const (
	stepCopied   = "copied"
	stepImported = "imported"
	stepWritten  = "written"
	stepDivided  = "divided"
	stepInPlace  = "in place"
)

// The steps after which an agent alone has handed its install over. The controller's one is
// between the first two.
const (
	stepOffered    = "offered"
	stepSettled    = "settled"
	stepPutAway    = "put away"
	stepHandedOver = "handed over"
)

func (o Options) reach(step string) error {
	if o.reached == nil {
		return nil
	}
	return o.reached(step)
}

// Run opens both databases, ready for the controller and the agent of one process.
func Run(ctx context.Context, o Options) (*store.Store, *agentstore.Store, error) {
	if err := o.stillOwn(ctx); err != nil {
		return nil, nil, err
	}
	decided, held, err := o.open(ctx)
	if err != nil {
		return nil, nil, err
	}
	// An install that is its own controller again hands nothing over.
	if err := held.ForgetOffer(ctx); err != nil {
		return nil, nil, errors.Join(err, held.Close(), decided.Close())
	}
	return decided, held, nil
}

// open divides a database that has the data of both roles, and opens the two.
func (o Options) open(ctx context.Context) (*store.Store, *agentstore.Store, error) {
	if err := o.settle(ctx); err != nil {
		return nil, nil, err
	}
	decided, err := store.Open(o.Controller)
	if err != nil {
		return nil, nil, err
	}
	folders, err := decided.OwnFolders(ctx)
	if err != nil {
		return nil, nil, errors.Join(err, decided.Close())
	}
	// The controller's database says which these are, also when there are none.
	held, err := OpenAgent(ctx, o, append([]string{}, folders...))
	if err != nil {
		return nil, nil, errors.Join(err, decided.Close())
	}
	if err := o.importAnew(ctx, decided, held); err != nil {
		return nil, nil, errors.Join(fmt.Errorf("import the backup repository: %w", err), held.Close(), decided.Close())
	}
	return decided, held, nil
}

// OpenAgent opens the agent's database. A new one takes the names and keys that this
// host's workspaces hold from their definitions and containers. known are the workspaces
// whose folders are to be there, for a database that is new. It is nil when the caller cannot
// know them, as beside no database of the controller: then the first assignments say so.
func OpenAgent(ctx context.Context, o Options, known []string) (*agentstore.Store, error) {
	held, err := agentstore.Open(o.Agent)
	if err != nil {
		return nil, err
	}
	if err := o.ready(ctx, held, known); err != nil {
		return nil, errors.Join(err, held.Close())
	}
	return held, nil
}

// sight is the workspace root from which a start imports.
type sight struct {
	// names are the workspaces that are there.
	names []string
	// host is which folder it is, for the agent to know it by: what the start took from it
	// can be no proof later, as when no workspace has a repository. It is "" for one that is
	// the host's only because an operator says so, which the agent takes in as it first looks
	// at it.
	host string
	// still fails when the path leads to another folder by now. An import reads the folders
	// by their paths, one after another, and a file that is not found says something only in
	// that root. So it is called after each of them and before the import commits.
	still func() error
}

// see looks at the workspace root. It refuses one that is not the known one, from which an
// import would take that what it had is gone, unless an operator has said that it is from now
// on.
func (o Options) see(known workspace.Known) (seen sight, err error) {
	opened, err := o.Workspaces.Open()
	if err != nil {
		return seen, err
	}
	defer opened.Close()
	is := opened.Identity()
	mark, unread := opened.Mark()
	switch {
	case known.Is(opened):
		seen.host = is
	case unread != nil:
		return seen, fmt.Errorf("this start has to read what the workspaces have, and nothing was changed: %w", unread)
	case !known.Accepts(mark):
		return seen, fmt.Errorf("this start has to read what the workspaces have, and nothing was changed: %w", known.NotTheHosts(opened, mark))
	}
	if seen.names, err = opened.Names(); err != nil {
		return seen, err
	}
	seen.still = func() error {
		now, err := o.Workspaces.Open()
		if err != nil {
			return err
		}
		defer now.Close()
		if now.Identity() != is {
			return &workspace.Unusable{Message: fmt.Sprintf("the workspace root %s was replaced by another folder while this start read what the workspaces have", o.Workspaces.Path())}
		}
		return nil
	}
	return seen, nil
}

// whole runs an import and then still, so that nothing is taken from a workspace root that has
// gone since the last file was read.
func whole[T any](still func() error, fn func(T) error) func(T) error {
	return func(tx T) error {
		if err := fn(tx); err != nil {
			return err
		}
		return still()
	}
}

func (o Options) ready(ctx context.Context, held *agentstore.Store, folders []string) error {
	lacks, err := held.Lacks(ctx, markProvisioned)
	if err != nil {
		return err
	}
	if lacks {
		known, err := held.Known(ctx)
		if err != nil {
			return err
		}
		if len(known.Folders) == 0 {
			known.Folders = folders
		}
		told := known.Folders != nil
		seen, err := o.see(known)
		if err != nil {
			return err
		}
		if err := o.importProvisioned(ctx, seen.names, seen.still, func(run func(holder) error) (bool, error) {
			return held.Import(ctx, markProvisioned, whole(seen.still, func(tx *agentstore.Tx) error {
				if told {
					if err := tx.HasFolders(known.Folders, seen.host); err != nil {
						return err
					}
				}
				return run(tx)
			}))
		}); err != nil {
			return err
		}
	}
	if o.WyrwoodAgent == "" {
		return nil
	}
	n, err := held.RecordAgent(ctx, o.WyrwoodAgent)
	if err == nil && n > 0 {
		o.Logf("menagerie: recorded Wyrwood agent %s on %d imported container names", o.WyrwoodAgent, n)
	}
	return err
}

// settle leaves the two databases as the table of the package documentation says, but for
// making a new one, whatever step an earlier start came to.
func (o Options) settle(ctx context.Context) error {
	unfinished := o.Agent + ".new"
	stage, err := store.StageOf(o.Controller)
	if err != nil {
		return err
	}
	there, err := agentstore.Exists(o.Agent)
	if err != nil {
		return err
	}
	whole, err := agentstore.Whole(unfinished)
	if err != nil && (stage == store.IsDivided || !errors.Is(err, agentstore.ErrDamaged)) {
		// Once the database is divided, that file is all there is of the agent's part.
		return err
	}
	if stage == store.NotDivided || stage == store.Missing && !there && !whole {
		if err := o.divide(ctx, unfinished); err != nil {
			return err
		}
		if err := o.reach(stepDivided); err != nil {
			return err
		}
		whole = true
	} else if stage == store.Missing {
		o.Logf("menagerie: the controller's database %s is missing, and this start makes a new one; the agent's is there and stays: this host's workspaces come back from it, and templates, backup repositories and policy settings have to be registered again", o.Controller)
	}
	if !whole {
		return remove(unfinished)
	}
	if err := o.putInPlace(unfinished, there); err != nil {
		return err
	}
	return o.reach(stepInPlace)
}

// putInPlace has a whole agent.db.new be agent.db. there says that there is one already.
func (o Options) putInPlace(unfinished string, there bool) error {
	if err := o.setAside(there); err != nil {
		return err
	}
	if err := store.Settle(unfinished, o.Agent); err != nil {
		return fmt.Errorf("the agent's data: %w", err)
	}
	return nil
}

func (o Options) divide(ctx context.Context, unfinished string) error {
	copied, err := store.CopyUndivided(ctx, o.Controller)
	if err != nil {
		return err
	}
	if copied != "" {
		o.Logf("menagerie: this release keeps the agent's data in a database of its own; the database of the earlier release is kept as %s, for a return to that release", copied)
	}
	if err := o.reach(stepCopied); err != nil {
		return err
	}
	data, err := store.OpenUndivided(o.Controller)
	if err != nil {
		return err
	}
	host, err := o.imports(ctx, data)
	if err != nil {
		return errors.Join(err, data.Close())
	}
	if err := o.reach(stepImported); err != nil {
		return errors.Join(err, data.Close())
	}
	return data.Divide(ctx, func(part store.Divided) error {
		if err := keep(ctx, part, unfinished, host); err != nil {
			return fmt.Errorf("divide Menagerie's data: %w", err)
		}
		return o.reach(stepWritten)
	})
}

// keep writes the agent's part to a new database at path: what the host holds, and the
// assignments of its workspaces, which the controller's part gives. host is the workspace root
// from which this start took the workspaces, "" when it took none.
func keep(ctx context.Context, part store.Divided, path, host string) error {
	if err := remove(path); err != nil {
		return err
	}
	held, err := agentstore.Open(path)
	if err != nil {
		return err
	}
	err = held.Update(ctx, func(tx *agentstore.Tx) error {
		var folders []string
		for _, h := range part.Holdings {
			if err := tx.Add(kept(h)); err != nil {
				return err
			}
			folders = append(folders, h.Workspace)
		}
		// Whether each is there, the first look says.
		if err := tx.HasFolders(folders, host); err != nil {
			return err
		}
		for _, id := range part.Imports {
			if err := tx.Imported(id); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil && len(part.Holdings) > 0 {
		var revision int64
		var assignments []agentprotocol.Assignment
		if revision, assignments, err = controller.Assignments(part.Tx, store.LocalHost, 0); err == nil {
			_, _, err = held.Assign(ctx, revision, assignments, "")
		}
	}
	// The last connection that closes leaves the whole database in its one file.
	return errors.Join(err, held.Close())
}

// remove removes a database that is not whole.
func remove(path string) error {
	for _, of := range []string{"", "-wal", "-shm", "-journal"} {
		if err := os.Remove(path + of); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("the agent's data: %w", err)
		}
	}
	return nil
}

// kept is a workspace of an undivided database as the agent keeps it.
func kept(h store.Holding) agentstore.Workspace {
	w := agentstore.Workspace{Name: h.Workspace, Named: agentstore.Named{Key: h.Key, Values: h.Values}, Removing: h.Removing,
		AppliedRevision: h.AppliedRevision, SelectionRevision: h.SelectionRevision}
	for _, n := range h.Names {
		w.Held.Names = append(w.Held.Names, agentstore.Name{Name: n.Name, Agent: n.Agent, Current: n.Current, BindingID: n.BindingID})
	}
	for _, k := range h.Keys {
		w.Held.Keys = append(w.Held.Keys, agentstore.Key(k))
	}
	if h.Failure != nil {
		failure := agentstore.ApplyFailure(*h.Failure)
		w.Failure = &failure
	}
	if !h.Imported {
		w.Declared = &agentstore.Declared{Policies: h.Declared.Policies, Values: h.Declared.Values}
	}
	return w
}

// setAside gives an agent.db of an earlier division another name. One in which nothing is
// goes.
func (o Options) setAside(there bool) error {
	if !there {
		return remove(o.Agent)
	}
	to, err := free(o.Agent + ".replaced")
	if err == nil {
		err = move(o.Agent, to)
	}
	if err != nil {
		return fmt.Errorf("the agent's data: %w", err)
	}
	o.Logf("menagerie: the agent's database of an earlier upgrade is kept as %s; this start made a new one from the database of the earlier release", to)
	return nil
}

// imports takes over what earlier releases keep elsewhere on the host, in this order. host is
// the workspace root from which it did, "" when there was nothing left to take over.
func (o Options) imports(ctx context.Context, data *store.Undivided) (host string, err error) {
	lacks, err := data.Lacks(ctx, markWorkspaces, markProvisioned, markApplied, backuprepos.ImportID, markSelections)
	if err != nil || !lacks {
		return "", err
	}
	var known workspace.Known
	if err := data.Update(ctx, func(tx store.UndividedTx) (err error) { known.Folders, err = tx.Workspaces(); return err }); err != nil {
		return "", err
	}
	seen, err := o.see(known)
	if err != nil {
		return "", err
	}
	ran, err := data.Import(ctx, markWorkspaces, func(tx store.UndividedTx) error {
		for _, name := range seen.names {
			if err := tx.AddWorkspace(name); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("import the workspaces: %w", err)
	}
	if ran {
		o.Logf("menagerie: imported %d workspaces into Menagerie's data", len(seen.names))
	}
	if err := o.importProvisioned(ctx, seen.names, seen.still, func(run func(holder) error) (bool, error) {
		return data.Import(ctx, markProvisioned, whole(seen.still, func(tx store.UndividedTx) error { return run(undividedHolder{tx}) }))
	}); err != nil {
		return "", err
	}
	if err := o.importApplied(ctx, data, seen.still); err != nil {
		return "", fmt.Errorf("import the applied versions: %w", err)
	}
	if err := o.importBackups(ctx, data, seen.names, seen.still); err != nil {
		return "", fmt.Errorf("import the backup repository: %w", err)
	}
	if err := o.importSelections(ctx, data, seen.still); err != nil {
		return "", fmt.Errorf("import the policy selections: %w", err)
	}
	return seen.host, nil
}

// markApplied takes over the version last applied to each workspace that has a
// registered template and whose applied version and commit the data do not know, from
// its applied record, by the one rule of applied.Reading. A workspace with no template
// takes its version when it joins one.
func (o Options) importApplied(ctx context.Context, data *store.Undivided, still func() error) error {
	known := 0
	ran, err := data.Import(ctx, markApplied, whole(still, func(tx store.UndividedTx) error {
		names, err := tx.Workspaces()
		if err != nil {
			return err
		}
		for _, name := range names {
			current, err := tx.AppliedVersion(name)
			if err != nil {
				return err
			}
			id, err := tx.WorkspaceTemplate(name)
			if err != nil {
				return err
			}
			if current != (store.AppliedVersion{}) || id == "" {
				continue
			}
			read, err := o.readRecord(tx, name, id, still)
			if err != nil {
				return err
			}
			if read {
				known++
			}
		}
		return nil
	}))
	if ran {
		o.Logf("menagerie: imported the applied versions of %d workspaces from their applied records", known)
	}
	return err
}

// readRecord gives a workspace the applied version that its record gives the template,
// and says whether it gives one.
func (o Options) readRecord(tx store.UndividedTx, name, template string, still func() error) (bool, error) {
	folder, err := o.Workspaces.FolderPath(name)
	if err != nil {
		return false, nil
	}
	record, err := applied.Read(folder)
	if gone := still(); gone != nil {
		return false, gone
	}
	if err != nil {
		return false, nil
	}
	tpl, err := tx.Template(template)
	if err != nil {
		return false, err
	}
	version := applied.Reading(record, tpl.ForRecord())
	return version != (store.AppliedVersion{}), tx.SetAppliedVersion(name, version)
}

// importBackups takes over the configuration's workspace-repository. That start, and no
// other, first gives each workspace folder that has no data its workspace, joined to the
// template its applied record names, so that a folder that was restored since an
// earlier release's first start takes the repository too. A workspace whose folder is
// away keeps its data.
func (o Options) importBackups(ctx context.Context, data *store.Undivided, folders []string, still func() error) error {
	return backuprepos.Import(func(id int, fn func(*store.Tx) error) (bool, error) {
		return data.Import(ctx, id, whole(still, func(tx store.UndividedTx) error {
			if o.WorkspaceRepository != "" {
				if err := o.addFolders(tx, folders, still); err != nil {
					return err
				}
			}
			return fn(tx.Tx)
		}))
	}, o.WorkspaceRepository, o.Logf)
}

// importAnew takes over the configuration's workspace-repository into a controller's database
// that was made anew. Each workspace folder first gets its workspace, which is the one that its
// agent knows it as, and for whose selection its agent reads the binding when it holds a name
// for it.
func (o Options) importAnew(ctx context.Context, decided *store.Store, held *agentstore.Store) error {
	var folders []string
	var known map[string]agentstore.Holding
	return backuprepos.Import(func(id int, fn func(*store.Tx) error) (bool, error) {
		if lacks, err := decided.Lacks(ctx, id); err != nil || !lacks {
			return false, err
		}
		own, err := decided.OwnHost(ctx)
		if err != nil {
			return false, err
		}
		if o.WorkspaceRepository != "" {
			root, err := held.Known(ctx)
			if err != nil {
				return false, err
			}
			seen, err := o.see(root)
			if err != nil {
				return false, err
			}
			folders = seen.names
			known = map[string]agentstore.Holding{}
			for _, name := range folders {
				if known[name], err = held.Holding(ctx, name); err != nil {
					return false, err
				}
			}
		}
		return decided.Import(ctx, id, func(tx *store.Tx) error {
			for _, name := range folders {
				if err := tx.AddFoundWorkspace(name, own, known[name].Folder.ID); err != nil {
					return err
				}
				if len(known[name].Held.Names) > 0 {
					if err := tx.LackSelection(name); err != nil {
						return err
					}
				}
			}
			return fn(tx)
		})
	}, o.WorkspaceRepository, o.Logf)
}

func (o Options) addFolders(tx store.UndividedTx, folders []string, still func() error) error {
	templates, err := tx.Templates()
	if err != nil {
		return err
	}
	for _, name := range folders {
		exists, err := tx.Exists(name)
		if err != nil {
			return err
		}
		if exists {
			continue
		}
		if err := tx.AddWorkspace(name); err != nil {
			return err
		}
		folder, err := o.Workspaces.FolderPath(name)
		if err != nil {
			return err
		}
		source := applied.Source(folder)
		if err := still(); err != nil {
			return err
		}
		i := slices.IndexFunc(templates, func(t store.Template) bool { return t.Source == source })
		if i < 0 {
			continue
		}
		if err := tx.SetWorkspaceTemplate(name, templates[i].ID); err != nil {
			return err
		}
		if _, err := o.readRecord(tx, name, templates[i].ID, still); err != nil {
			return err
		}
	}
	return nil
}

// markSelections takes what each workspace's definition declares. It asks Wyrwood for
// nothing: a workspace whose current name is the declared one waits for its agent to
// read the binding.
func (o Options) importSelections(ctx context.Context, data *store.Undivided, still func() error) error {
	_, err := data.Import(ctx, markSelections, whole(still, func(tx store.UndividedTx) error {
		names, err := tx.Workspaces()
		if err != nil {
			return err
		}
		for _, name := range names {
			folder, err := o.Workspaces.FolderPath(name)
			if err != nil {
				return err
			}
			def, unread := o.Runtime.Definition(folder)
			if err := still(); err != nil {
				return err
			}
			holding, err := tx.Holding(name)
			if err != nil {
				return err
			}
			var declared store.Declared
			var key *provisioning.Key
			declared.Policies, declared.Values, key = provisioning.DeclaredSelection(def)
			if key != nil {
				declared.Key = (*store.HeldKey)(key)
			}
			// A definition that cannot be read does not say that it declares nothing, so what
			// the binding holds is asked for then too.
			bound := slices.ContainsFunc(holding.Names, func(n store.HeldName) bool {
				return n.Current && (unread != nil || def.Block != nil && n.Name == def.ContainerName)
			})
			if err := tx.ImportSelection(name, declared, bound); err != nil {
				return err
			}
			if !bound {
				o.reportValues(name, declared.Values)
			}
		}
		return nil
	}))
	return err
}

// reportValues names each imported value that is not the workspace's name, so that an
// operator sees a workspace whose values reach past its own key.
func (o Options) reportValues(name string, values map[string]string) {
	for _, value := range slices.Sorted(maps.Keys(values)) {
		if values[value] != name {
			o.Logf("menagerie: imported value %s=%s of workspace %s differs from its name", value, values[value], name)
		}
	}
}
