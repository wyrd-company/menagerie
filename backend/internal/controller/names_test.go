package controller_test

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/controller/controllertest"
	"github.com/wyrd-company/menagerie/backend/internal/store"
)

// These tests make their cases from the table of names in the package documentation.
// They have everything happen to a name that can, once and in each order of two, and
// compare what the data has then with the row, or the rows, that say so.

// nameRow is a row of the table of names.
type nameRow struct{ happens, in, has, then, data string }

func nameTable(t *testing.T) []nameRow {
	t.Helper()
	source, err := os.ReadFile("doc.go")
	if err != nil {
		t.Fatal(err)
	}
	_, text, ok := strings.Cut(string(source), "Its host has  Then      The data\n")
	text, _, _ = strings.Cut(text, "\n//\n")
	if !ok {
		t.Fatal("the package documentation has no table of names")
	}
	var rows []nameRow
	for _, line := range strings.Split(text, "\n") {
		c := columns.Split(strings.TrimPrefix(line, "//\t"), -1)
		if len(c) != 5 {
			t.Fatalf("the row %q has %d columns", line, len(c))
		}
		rows = append(rows, nameRow{c[0], c[1], c[2], c[3], c[4]})
	}
	return rows
}

var (
	nameStates = []string{"free", "creating", "held"}
	presences  = []string{"nothing", "itself", "something", "another", "unsaid"}
)

// TestTheTableOfNamesSaysWhatHappensInEachState holds the table to every pair of what can
// happen and a state, with everything that a host can have.
func TestTheTableOfNamesSaysWhatHappensInEachState(t *testing.T) {
	// The states that each can happen in.
	possible := map[string][]string{
		"a create is asked for":   nameStates,
		"its create is over":      {"creating"},
		"its host reports":        {"creating", "held"},
		"a later process reports": {"creating", "held"},
		"another host reports":    {"creating", "held"},
		"a host reports":          {"free"},
	}
	covered := map[string]int{}
	for _, row := range nameTable(t) {
		if possible[row.happens] == nil || !slices.Contains(nameStates, row.then) {
			t.Errorf("a row that no test has: %v", row)
		}
		for _, has := range presences {
			if row.has == has || row.has == "-" {
				covered[strings.Join([]string{row.happens, row.in, has}, "/")]++
			}
		}
	}
	for happens, in := range possible {
		for _, state := range nameStates {
			for _, has := range presences {
				want := 0
				if slices.Contains(in, state) {
					want = 1
				}
				if state == "free" && has == "something" && happens == "a create is asked for" {
					want = 0 // A host that has something has found it.
				}
				if state == "free" && (has == "itself" || has == "another") {
					want = 0 // Both say something of the workspace that has the name.
				}
				if key := strings.Join([]string{happens, state, has}, "/"); covered[key] != want {
					t.Errorf("%s: %d rows, not %d", key, covered[key], want)
				}
			}
		}
	}
}

const sample = "sample"

// usedRows is held to say which rows a case had.
var usedRows sync.Mutex

// account is what the table says of a name so far.
type account struct {
	t    *testing.T
	rows []nameRow
	used map[nameRow]bool
	// have is what each host last reported.
	have map[string]string
	// state is whose the name is, on where, and whole whether its data has what a create
	// gave it. discoveries are how often it was found.
	state, on   string
	whole       bool
	discoveries int
	// workspaces are how many had the name, the present one included.
	workspaces int
}

// naming is a name and the agents of two hosts that say what the test has them say.
type naming struct {
	*rig
	*account
	peers map[string]*peer
	// away says that the data is in use by something else.
	away bool
	// create is the job of the last create, and shown says that its first event came.
	create string
	shown  bool
	// happened is what each step was for the table, in its order.
	happened []happening
	// told is the workspace that the hosts' assignments name while the data is away, by its
	// number.
	told int
}

type happening struct {
	host string
	to   func(a *account)
	// inventory is what the host has in the inventory of a new session, "" for none, and
	// later says that another process of the agent sent it.
	inventory string
	later     bool
}

// happens takes something that happened on a host.
func (n *naming) happens(host string, to func(a *account)) {
	n.Helper()
	n.happened = append(n.happened, happening{host: host, to: to})
	to(n.account)
}

// connects takes a new session of a host and its inventory.
func (n *naming) connects(host, has string, later bool) {
	n.Helper()
	named := n.named()
	to := func(a *account) { a.reports(host, has, later, named) }
	n.happened = append(n.happened, happening{host, to, has, later})
	to(n.account)
}

var bothHosts = []string{controllertest.Host, otherHost}

// follows takes what the table says of something that happened, where its host has what
// there says.
func (a *account) follows(happens, there string) {
	a.t.Helper()
	i := slices.IndexFunc(a.rows, func(row nameRow) bool {
		return row.happens == happens && row.in == a.state && (row.has == there || row.has == "-")
	})
	if i < 0 {
		a.t.Fatalf("no row says what happens: %s, %s, %s", happens, a.state, there)
	}
	row := a.rows[i]
	a.used[row] = true
	a.state = row.then
	switch row.data {
	case "begins":
		a.on, a.whole = controllertest.Host, true
		a.workspaces++
	case "goes", "is found":
		a.on, a.whole = "", false
		for host, has := range a.have {
			if has == "itself" || has == "another" {
				a.have[host] = "something" // The one that had the name is no more.
			}
		}
	}
	if a.on != "" {
		return
	}
	// What the text below the table says of a free name.
	for _, host := range bothHosts {
		if a.have[host] == "something" {
			a.state, a.on = "held", host
			a.discoveries++
			a.workspaces++
			break
		}
	}
	if (a.state == "held") != (a.on != "") {
		a.t.Fatalf("the row %v finds a workspace that no host has", row)
	}
}

// named is the workspace that the hosts' assignments name, by its number.
func (n *naming) named() int {
	if n.away {
		return n.told
	}
	return n.workspaces
}

// assignedTo is the workspace that a host's assignments give the name, "" for none.
func (p *peer) assignedTo() string {
	synctest.Wait()
	for _, a := range p.assigned.Assignments {
		if a.Workspace == sample {
			return a.WorkspaceID
		}
	}
	return ""
}

// can says whether a host can say that it has this. The workspace that its assignments name,
// or another one instead, is there only when they name one.
func (p *peer) can(has string) bool {
	return has != "itself" && has != "another" || p.assignedTo() != ""
}

// reported is what a host says of the name.
func (p *peer) reported(has string) agentprotocol.ReportedWorkspace {
	p.Helper()
	out := agentprotocol.ReportedWorkspace{Workspace: sample, State: map[string]string{"nothing": "no-folder", "itself": "stopped", "something": "stopped", "another": "stopped", "unsaid": "unknown"}[has]}
	switch id := p.assignedTo(); has {
	case "itself":
		out.WorkspaceID = &id
	case "another":
		out.EndedWorkspaceID = &id
	}
	return out
}

func (p *peer) sends(report agentprotocol.Report) {
	p.Helper()
	if err := p.session.Send(p.Context(), report); err != nil {
		p.Error(err)
	}
	// One that has not arrived is lost with its session.
	synctest.Wait()
}

// inventories sends a whole inventory that has this of the name.
func (p *peer) inventories(has string) {
	p.Helper()
	all := agentprotocol.Inventory{Host: p.hello.Host, Workspaces: []agentprotocol.ReportedWorkspace{}}
	if has != "nothing" {
		all.Workspaces = append(all.Workspaces, p.reported(has))
	}
	p.sends(all)
}

// reports takes what the table says of a host's report, whose assignments named the
// workspace with this number.
func (a *account) reports(host, has string, later bool, named int) {
	a.t.Helper()
	if (has == "itself" || has == "another") && (a.state == "free" || a.on != host || a.workspaces != named) {
		has = "something" // The one that it says it of has the name no more.
	}
	a.have[host] = has
	switch {
	case a.state == "free":
		a.follows("a host reports", has)
	case a.on != host:
		a.follows("another host reports", a.have[a.on])
	case later:
		a.follows("a later process reports", has)
	default:
		a.follows("its host reports", has)
	}
}

// asked is the command of the last create that waits for its answer, nil for none.
func (n *naming) asked() (command *asking) {
	synctest.Wait()
	p := n.peers[controllertest.Host]
	for len(p.asked) > 0 {
		a := <-p.asked
		if start, ok := a.params.(agentprotocol.StartJob); ok && start.JobID == n.create {
			command = a
		}
	}
	return command
}

// event sends the next event of the create's job.
func (n *naming) event(id int64, kind, data string) {
	n.Helper()
	n.peers[controllertest.Host].tells(n.create, sample, "create", id, kind, data)
}

// ends ends the create's job.
func (n *naming) ends(data string) {
	n.Helper()
	if !n.shown {
		n.event(1, "state", running)
	}
	n.event(2, "result", data)
	n.create = ""
}

func (n *naming) creates() bool { return n.state == "creating" && n.create != "" }

// step is one thing that happens to a name. It is false when it cannot happen now.
type step struct {
	name string
	// host is whose agent does it, "" for a manager.
	host string
	// reads says that a manager's request or a controller that starts reads the data, which
	// it cannot while that is in use.
	reads bool
	does  func(n *naming) bool
}

// steps are all that can happen, with each way in which it does.
func steps() []step {
	out := []step{
		{"a create is asked for", "", true, func(n *naming) bool {
			created := n.state == "free"
			s := make(chan started, 1)
			go func() { job, err := n.hosts.Start(n.Context(), n.command("create", sample)); s <- started{job, err} }()
			synctest.Wait()
			if refused := len(s) > 0; refused == created {
				n.Fatalf("the create is refused: %v", refused)
			}
			n.happens("", func(a *account) { a.follows("a create is asked for", a.have[controllertest.Host]) })
			if !created {
				if s := <-s; !errors.Is(s.err, store.ErrExists) {
					n.Errorf("a second create of one name gets %v", s.err)
				}
				return true
			}
			n.shown, n.create = false, n.peers[controllertest.Host].last(n)
			return true
		}},
		{"its agent refuses it", controllertest.Host, false, func(n *naming) bool {
			if !n.creates() || n.shown {
				return false
			}
			command := n.asked()
			if command == nil && n.away {
				return false // It waits for its assignment.
			}
			if command == nil {
				n.Fatal("the agent is not asked")
			}
			command.with(nil, &agentprotocol.Error{Kind: "workspace-exists", Message: "refused"})
			n.create = ""
			n.happens(controllertest.Host, func(a *account) { a.follows("its create is over", a.have[controllertest.Host]) })
			return true
		}},
		{"it ends because someone made the folder", controllertest.Host, false, func(n *naming) bool {
			if !n.creates() {
				return false
			}
			n.ends(result("failed", "workspace-exists"))
			n.happens(controllertest.Host, func(a *account) { a.follows("its create is over", a.have[controllertest.Host]) })
			return true
		}},
		{"the controller starts again, and nobody names its job", controllertest.Host, true, func(n *naming) bool {
			n.starts()
			for _, host := range bothHosts {
				n.peers[host].returns()
			}
			if n.state == "creating" {
				n.happens(controllertest.Host, func(a *account) { a.follows("its create is over", a.have[a.on]) })
			}
			n.create = ""
			return true
		}},
		{"the controller starts again, and its job is named", controllertest.Host, true, func(n *naming) bool {
			if !n.creates() {
				return false
			}
			n.starts()
			job := agentprotocol.Job{JobID: n.create, Workspace: sample, Operation: "create", LastEventID: 1}
			n.peers[controllertest.Host].returns(job)
			// Its agent has begun it, also when this controller never heard of that.
			n.event(1, "state", running)
			n.shown = true
			n.peers[otherHost].returns()
			return true
		}},
	}
	for _, data := range []string{result("succeeded", ""), result("failed", "k"), result("ended", "")} {
		out = append(out, step{"it ends, " + data, controllertest.Host, false, func(n *naming) bool {
			if !n.creates() {
				return false
			}
			n.ends(data)
			n.happens(controllertest.Host, func(a *account) { a.follows("its create is over", a.have[controllertest.Host]) })
			return true
		}})
	}
	for _, has := range presences {
		out = append(out, step{"the controller and " + controllertest.Host + ", which has " + has + ", start again", controllertest.Host, true, func(n *naming) bool {
			p := n.peers[controllertest.Host]
			if !p.can(has) {
				return false
			}
			n.starts()
			p.restarts()
			p.inventories(has)
			n.connects(controllertest.Host, has, true)
			n.create = ""
			n.peers[otherHost].returns()
			return true
		}})
	}
	for _, has := range presences {
		for _, host := range bothHosts {
			// named are the jobs that its agent has.
			named := func(n *naming) (jobs []agentprotocol.Job) {
				if n.creates() && host == controllertest.Host {
					job := agentprotocol.Job{JobID: n.create, Workspace: sample, Operation: "create"}
					if n.shown {
						job.LastEventID = 1
						jobs = append(jobs, job)
					}
				}
				return jobs
			}
			out = append(out, step{host + " reports " + has, host, false, func(n *naming) bool {
				p, named := n.peers[host], n.named()
				if !p.can(has) {
					return false
				}
				p.sends(agentprotocol.WorkspaceReport{Report: p.reported(has)})
				n.happens(host, func(a *account) { a.reports(host, has, false, named) })
				return true
			}}, step{host + " connects again and has " + has, host, false, func(n *naming) bool {
				p := n.peers[host]
				if !p.can(has) {
					return false
				}
				p.returns(named(n)...)
				p.inventories(has)
				n.connects(host, has, false)
				return true
			}}, step{host + " restarts and has " + has, host, false, func(n *naming) bool {
				p := n.peers[host]
				if !p.can(has) {
					return false
				}
				p.restarts()
				p.inventories(has)
				n.connects(host, has, true)
				if host == controllertest.Host {
					n.create = ""
				}
				return true
			}})
		}
	}
	return out
}

// starts starts the controller again. The agents have not connected to it yet.
func (n *naming) starts() {
	n.stopController()
	n.startController()
	for _, p := range n.peers {
		p.cut()
		p.network.Reach(n.hosts)
	}
}

// last is the job of the create that the agent is asked for.
func (p *peer) last(n *naming) string {
	p.Helper()
	synctest.Wait()
	if len(p.asked) == 0 {
		return ""
	}
	a := <-p.asked
	// It waits for its answer.
	p.asked <- a
	return a.params.(agentprotocol.StartJob).JobID
}

// origin brings the name into a state.
type origin struct {
	name  string
	bring func(n *naming)
	// pairs says that the pairs begin with it, and away that they do with the data away too.
	pairs, away bool
}

// nameOrigins are the ways into each state, with what each host has.
func nameOrigins() []origin {
	does := func(n *naming, names ...string) {
		n.Helper()
		all := steps()
		for _, name := range names {
			i := slices.IndexFunc(all, func(s step) bool { return s.name == name })
			if i < 0 || !all[i].does(n) {
				n.Fatalf("it does not happen: %s", name)
			}
			synctest.Wait()
		}
	}
	begun := func(n *naming) {
		does(n, "a create is asked for")
		n.event(1, "state", running)
		n.shown = true
	}
	a, b := controllertest.Host, otherHost
	return []origin{
		{"free", func(*naming) {}, true, false},
		{"free, unsaid here", func(n *naming) { does(n, a+" reports unsaid") }, false, false},
		{"free, unsaid there", func(n *naming) { does(n, b+" reports unsaid") }, false, false},
		{"creating, sent", func(n *naming) { does(n, "a create is asked for") }, true, false},
		{"creating, begun", begun, true, true},
		{"creating, with its folder", func(n *naming) { begun(n); does(n, a+" reports itself") }, true, false},
		{"creating, with a folder that someone made", func(n *naming) { begun(n); does(n, a+" reports something") }, true, false},
		{"creating, with a folder unsaid", func(n *naming) { begun(n); does(n, a+" reports unsaid") }, false, false},
		{"creating, with a folder there", func(n *naming) { begun(n); does(n, b+" reports something") }, false, false},
		{"creating, sent, with a folder here and there", func(n *naming) {
			does(n, "a create is asked for", a+" reports something", b+" reports something")
		}, false, false},
		{"held here", func(n *naming) { does(n, a+" reports something") }, false, false},
		{"held here, unsaid", func(n *naming) { does(n, a+" reports something", a+" reports unsaid") }, false, false},
		{"held here, with a folder there", func(n *naming) { does(n, a+" reports something", b+" reports something") }, true, true},
		{"held there, with a folder here", func(n *naming) { does(n, b+" reports something", a+" reports something") }, false, false},
		{"held by a create", func(n *naming) { begun(n); does(n, a+" reports itself", "it ends, "+result("succeeded", "")) }, true, false},
	}
}

// inNaming runs a test on a name that is brought into a state.
func inNaming(t *testing.T, bring func(n *naming), test func(n *naming)) {
	rows := nameTable(t)
	amongPeers(t, func(r *rig) {
		n := &naming{rig: r, peers: map[string]*peer{}, account: &account{t: r.T, rows: rows, used: map[nameRow]bool{}, have: map[string]string{}, state: "free"}}
		r.several, r.backups = true, r.repositories("backups")[0].ID
		for _, host := range bothHosts {
			n.peers[host] = r.peerOn(host)
			n.peers[host].quiet, n.have[host] = true, "nothing"
			n.peers[host].inventories("nothing")
			synctest.Wait()
		}
		bring(n)
		synctest.Wait()
		test(n)
	})
}

// is what the data say of the name.
func (n *naming) is() string {
	n.Helper()
	out := ""
	if err := n.data.Update(n.Context(), func(tx *store.Tx) error {
		on, err := tx.Host(sample)
		if err != nil {
			return err
		}
		_, creating, err := tx.Creating(sample)
		if err != nil {
			return err
		}
		_, whole, err := tx.WorkspaceBackupRepository(sample)
		if err != nil {
			return err
		}
		out = describe(on, creating, whole)
		return nil
	}); err != nil {
		n.Fatal(err)
	}
	return out
}

func describe(on string, creating, whole bool) string {
	switch {
	case on == "":
		return "free"
	case creating:
		return fmt.Sprintf("creating on %s, with its backup repository %v", on, whole)
	}
	return fmt.Sprintf("held on %s, with its backup repository %v", on, whole)
}

func (a *account) says() string {
	return fmt.Sprintf("%s, found %d times", describe(a.on, a.state == "creating", a.whole), a.discoveries)
}

// holds compares the data, the assignments of each host and the log with the table. Any of
// these accounts will do.
func (n *naming) holds(accounts ...*account) {
	n.Helper()
	synctest.Wait()
	found := 0
	for _, line := range n.logged {
		if strings.Contains(line, "found workspace "+sample) {
			found++
		}
	}
	got := fmt.Sprintf("%s, found %d times", n.is(), found)
	i := slices.IndexFunc(accounts, func(a *account) bool { return a.says() == got })
	if i < 0 {
		n.Errorf("the name is %s, not %s", got, accounts[0].says())
		return
	}
	for host, p := range n.peers {
		assigned := slices.ContainsFunc(p.assigned.Assignments, func(a agentprotocol.Assignment) bool { return a.Workspace == sample })
		if assigned != (host == accounts[i].on) {
			n.Errorf("%s is assigned the workspace: %v, and it is on %q", host, assigned, accounts[i].on)
		}
	}
}

// orders are the accounts of what happened after before, while the data was away. What
// happens on two hosts has no order then, and an inventory is lost with its session when
// the next one opens before the session has taken it.
func (n *naming) orders(before account) []*account {
	out := []*account{n.account}
	if len(n.happened) < 2 {
		return out
	}
	first, second := n.happened[0], n.happened[1]
	before.have = maps.Clone(before.have)
	switch {
	case first.host != second.host:
		second.to(&before)
		first.to(&before)
	case first.inventory != "" && second.inventory != "":
		before.reports(second.host, second.inventory, first.later || second.later, before.workspaces)
	default:
		return out
	}
	return append(out, &before)
}

// everyPair has TestWhatHappensToAName do all pairs. They take minutes, so a run of all
// tests does one in pairShare of them.
var everyPair = os.Getenv("MENAGERIE_TEST_EVERY_PAIR") != ""

const pairShare = 12

// TestWhatHappensToAName has each thing happen to a name from every origin, and each two
// one after the other from one origin of each state, with the data at hand and with the
// data away until all of it has happened. Of the pairs it does another share from each
// origin.
func TestWhatHappensToAName(t *testing.T) {
	all := append([]step{{name: ""}}, steps()...)
	used := map[nameRow]bool{}
	t.Run("each", func(t *testing.T) {
		for i, origin := range nameOrigins() {
			for j, first := range all[1:] {
				for k, second := range all {
					for database, begins := range databases {
						if database != "" && (first.reads || second.reads) {
							continue
						}
						if second.name != "" && (!origin.pairs || database == "while slow" && !origin.away || database == "while busy" || !everyPair && (i+j+k)%pairShare != 0) {
							continue
						}
						t.Run(strings.Join([]string{origin.name, first.name, cmp.Or(second.name, "nothing more"), database}, "/"), func(t *testing.T) {
							inNaming(t, origin.bring, func(n *naming) {
								before := *n.account
								before.have, n.happened, n.away, n.told = maps.Clone(n.have), nil, database != "", n.workspaces
								over := begins(n.rig)
								defer over()
								if !first.does(n) {
									return
								}
								if database == "" {
									n.holds(n.account)
								}
								if second.name != "" && !second.does(n) {
									return
								}
								if over(); database == "" {
									n.holds(n.account)
								} else {
									synctest.Wait()
									n.holds(n.orders(before)...)
								}
								if t.Failed() {
									return
								}
								usedRows.Lock()
								defer usedRows.Unlock()
								for row := range n.used {
									used[row] = true
								}
							})
						})
					}
				}
			}
		}
	})
	for _, row := range nameTable(t) {
		if !used[row] {
			t.Errorf("no case has: %v", row)
		}
	}
}

// TestAFolderThatAnInventoryLeavesOutIsNotFound has the folder go whose name another host's
// workspace has, and its host say so with a whole inventory. When the name is free later, there
// is nothing to find.
func TestAFolderThatAnInventoryLeavesOutIsNotFound(t *testing.T) {
	inNaming(t, func(*naming) {}, func(n *naming) {
		here, there := n.peers[controllertest.Host], n.peers[otherHost]
		here.inventories("something")
		there.inventories("something")
		there.inventories("nothing")
		here.inventories("nothing")
		synctest.Wait()
		if got := n.is(); got != "free" {
			n.Errorf("the name is %s", got)
		}
	})
}

// TestAWorkspaceThatIsFoundWhenItsNameGetsFreeBacksUpNowhere has the workspace that kept a
// name from another host's folder go.
func TestAWorkspaceThatIsFoundWhenItsNameGetsFreeBacksUpNowhere(t *testing.T) {
	inNaming(t, func(n *naming) {
		for _, name := range []string{controllertest.Host + " reports something", otherHost + " reports something"} {
			all := steps()
			all[slices.IndexFunc(all, func(s step) bool { return s.name == name })].does(n)
			synctest.Wait()
		}
		if err := n.data.Update(n.Context(), func(tx *store.Tx) error { return tx.SetWorkspaceBackupRepository(sample, n.rig.backups) }); err != nil {
			n.Fatal(err)
		}
	}, func(n *naming) {
		taken := func(want ...string) {
			n.Helper()
			var names []string
			err := n.data.Update(context.Background(), func(tx *store.Tx) (err error) { names, err = tx.NamesTaken(otherHost); return err })
			if err != nil || !slices.Equal(names, want) {
				n.Errorf("the folders of %s whose name another host has are %q, %v", otherHost, names, err)
			}
		}
		taken(sample)
		if got := n.is(); got != describe(controllertest.Host, false, true) {
			n.Fatalf("the name is %s", got)
		}
		n.peers[controllertest.Host].sends(agentprotocol.WorkspaceReport{Report: n.peers[controllertest.Host].reported("nothing")})
		synctest.Wait()
		if got := n.is(); got != describe(otherHost, false, false) {
			n.Errorf("the name is %s", got)
		}
		taken()
		if err := n.data.RemoveBackupRepository(n.Context(), n.rig.backups); err != nil {
			n.Errorf("a workspace still backs up there: %v", err)
		}
	})
}

// TestAFoundWorkspaceIsTheOneThatItsHostKnows has a host report a folder with the ID that a
// controller gave it earlier, whose data this one does not have. The workspace that is found keeps
// that ID, unless this controller has a use of its own for it.
func TestAFoundWorkspaceIsTheOneThatItsHostKnows(t *testing.T) {
	known, copied, old := idOf("known"), idOf("copied"), idOf("old")
	has := func(id string) agentprotocol.WorkspaceReport {
		out := agentprotocol.ReportedWorkspace{Workspace: sample, State: "stopped"}
		if id != "" {
			out.WorkspaceID = &id
		}
		return agentprotocol.WorkspaceReport{Report: out}
	}
	gone := agentprotocol.WorkspaceReport{Report: agentprotocol.ReportedWorkspace{Workspace: sample, State: agentprotocol.StateNoFolder}}
	for name, c := range map[string]struct {
		// before is what this controller has, and happens what its hosts say.
		before  func(r *rig)
		happens func(r *rig, here, there *peer)
		// on is the host that has the name then, and is its ID, "" for a new one.
		on, is string
	}{
		"nobody has it":             {happens: func(_ *rig, here, _ *peer) { here.sends(has(known)) }, on: controllertest.Host, is: known},
		"its host does not know it": {happens: func(_ *rig, here, _ *peer) { here.sends(has("")) }, on: controllertest.Host},
		"another workspace has it": {before: func(r *rig) {
			r.changes(func(tx *store.Tx) error { return tx.AddFoundWorkspace("another", otherHost, known) })
		}, happens: func(_ *rig, here, _ *peer) { here.sends(has(known)) }, on: controllertest.Host},
		"another host has a folder of the name": {happens: func(_ *rig, here, there *peer) {
			here.sends(has(known))
			there.sends(has(copied))
		}, on: controllertest.Host, is: known},
		"the name was another host's": {happens: func(_ *rig, here, there *peer) {
			here.sends(has(known))
			there.sends(has(copied))
			here.sends(gone)
		}, on: otherHost, is: copied},
		"the name was another host's, whose data were copied": {happens: func(_ *rig, here, there *peer) {
			here.sends(has(known))
			there.sends(has(known))
			here.sends(gone)
		}, on: otherHost},
		"the data are of an earlier one": {before: func(r *rig) {
			r.changes(func(tx *store.Tx) error {
				return errors.Join(tx.AddFoundWorkspace(sample, controllertest.Host, old), tx.SetWorkspaceBackupRepository(sample, r.backups))
			})
		}, happens: func(_ *rig, here, _ *peer) {
			report := has(known)
			report.Report.EndedWorkspaceID = &old
			here.sends(report)
		}, on: controllertest.Host, is: known},
		"a create has the name until it fails": {happens: func(r *rig, here, _ *peer) {
			asked := r.ask("create", sample)
			_, a := next[agentprotocol.StartJob](here)
			here.sends(has(known))
			if exists, creating := here.assignedTo(), r.creating(sample); exists == known || !creating {
				r.Errorf("while it is created it is %q, creating %t", exists, creating)
			}
			a.with(nil, &agentprotocol.Error{Kind: "workspace-exists", Message: "there is a folder"})
			if s := <-asked; s.err == nil {
				r.Error("the create began")
			}
		}, on: controllertest.Host, is: known},
	} {
		t.Run(name, func(t *testing.T) {
			amongPeers(t, func(r *rig) {
				r.backups, r.several = r.repositories("old")[0].ID, true
				peers := map[string]*peer{controllertest.Host: r.peerOn(controllertest.Host), otherHost: r.peerOn(otherHost)}
				if c.before != nil {
					c.before(r)
				}
				c.happens(r, peers[controllertest.Host], peers[otherHost])
				synctest.Wait()
				var on, id, backups string
				r.changes(func(tx *store.Tx) (err error) {
					if on, err = tx.Host(sample); err != nil {
						return err
					}
					if id, err = tx.WorkspaceID(sample); err != nil {
						return err
					}
					b, _, err := tx.WorkspaceBackupRepository(sample)
					backups = b.ID
					return err
				})
				if on != c.on || id == "" || c.is != "" && id != c.is || c.is == "" && slices.Contains([]string{known, copied, old}, id) {
					r.Errorf("the workspace on %s is %q, not %q on %s", on, id, c.is, c.on)
				}
				if backups != "" {
					r.Errorf("a workspace that was found backs up to %q", backups)
				}
				if got := peers[c.on].assignedTo(); got != id {
					r.Errorf("its host is told that it is %q, not %q", got, id)
				}
			})
		})
	}
}

// creating says whether a create has the name.
func (r *rig) creating(name string) (creating bool) {
	r.Helper()
	r.changes(func(tx *store.Tx) (err error) { _, creating, err = tx.Creating(name); return err })
	return creating
}

// TestTheLogSaysWhereADroppedWorkspaceBackedUp has a host say that it has ended the workspace that
// the controller has, and that another folder of the name is there. The log names the repository,
// once. A folder that is only gone is nothing to say.
func TestTheLogSaysWhereADroppedWorkspaceBackedUp(t *testing.T) {
	const line = "menagerie: dropped workspace " + sample + ", which host " + controllertest.Host + " has ended: the folder there counts as another one"
	for name, c := range map[string]struct {
		backsUp bool
		has     string
		want    []string
	}{
		"it backed up":               {true, "another", []string{line + " and is not backed up; the dropped one backed up to old; if the workspace that is listed now is the same one, Move backups attaches that repository again"}},
		"it had no repository":       {false, "another", []string{line + "; the dropped one had no backup repository"}},
		"its folder is gone":         {true, "nothing", nil},
		"its folder is there":        {true, "itself", nil},
		"its host does not know yet": {true, "something", nil},
	} {
		t.Run(name, func(t *testing.T) {
			amongPeers(t, func(r *rig) {
				old := r.repositories("old")[0]
				p := r.peerOn(controllertest.Host)
				r.on(controllertest.Host, sample)
				if c.backsUp {
					r.backsUp(sample, old)
				}
				report := agentprotocol.WorkspaceReport{Report: p.reported(c.has)}
				p.sends(report)
				p.sends(report)
				p.returns()
				p.sends(agentprotocol.Inventory{Host: p.hello.Host, Workspaces: []agentprotocol.ReportedWorkspace{report.Report}})
				synctest.Wait()
				var got []string
				r.mu.Lock()
				defer r.mu.Unlock()
				for _, l := range r.logged {
					if strings.Contains(l, "dropped") {
						got = append(got, l)
					}
				}
				if !slices.Equal(got, c.want) {
					r.Errorf("the log says %q, not %q", got, c.want)
				}
			})
		})
	}
}
