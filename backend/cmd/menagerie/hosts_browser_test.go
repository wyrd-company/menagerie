//go:build pocketid && browser && image && acceptance

package main

import (
	"context"
	"encoding/json"
	"os"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
)

// TestHostsBrowserFixture prepares the live UI test. Both legacy installs use the
// last release's UI and API, with their own databases and running workspaces.
// The browser approves the second install and decides what becomes of its names.
func TestHostsBrowserFixture(t *testing.T) {
	s := openRig(t)
	review := len(s.Hosts) == 4
	if len(s.Hosts) != 2 && !review {
		t.Fatalf("the browser fixture needs two hosts, or four for review: %+v", s.Hosts)
	}
	joining, keeping := s.Hosts[0], s.Hosts[1]
	enrolledHosts := s.Hosts
	if review {
		enrolledHosts = s.Hosts[:3]
	}
	for _, h := range enrolledHosts {
		if enrolled, _ := s.hosts(); enrolled[h.Name].Name == "" {
			s.approve(h)
		}
		s.connected(h)
	}
	s.registers()
	if review {
		s.create(s.Hosts[2], "meadow")
		s.create(s.Hosts[2], "lighthouse")
	}

	keeper := s.installs(keeping)
	keeper.worksIn("workspace", "shared", "harbour")
	keeper.runs(s.testedImage(), keeper.alone)
	keeper.approves()
	keeper.awaits("done")
	within(t, seenLimit, "the first install has its workspaces", func() bool {
		enrolled, _ := s.hosts()
		return slices.Contains(enrolled[keeping.Name].Workspaces, "shared")
	})

	incoming := s.installs(joining)
	incoming.worksIn("workspace", "shared", "orchard")
	incoming.runs(s.testedImage(), incoming.alone)
	pendingHost, pendingContainer := joining.Name, incoming.own
	if review {
		incoming.approves()
		waiting := incoming.awaits("waiting")
		if len(waiting.NameTaken) != 1 || waiting.NameTaken[0].Name != "shared" || waiting.Confirmed {
			t.Fatalf("the second install waits for %+v", waiting)
		}
		away, spare := s.Hosts[2], s.Hosts[3]
		if err := s.engines[away.Name].ContainerStop(context.Background(), away.Agent, container.StopOptions{}); err != nil {
			t.Fatal(err)
		}
		within(t, seenLimit, "the third host is away with its workspaces", func() bool {
			enrolled, _ := s.hosts()
			host := enrolled[away.Name]
			return !host.Connected && slices.Contains(host.Workspaces, "meadow")
		})
		pendingHost, pendingContainer = spare.Name, s.agent(spare)
	}
	var fingerprint string
	keyInLog := regexp.MustCompile(`this host (?:has|made) the key (SHA256:\S+), which a manager has to approve once for the host ` + regexp.QuoteMeta(pendingHost) + `\b`)
	within(t, connectLimit, "the waiting fingerprint also appears in the agent log", func() bool {
		line := keyInLog.FindStringSubmatch(pendingContainer.logs(time.Time{}))
		_, pending := s.hosts()
		if line == nil || line[1] != pending[pendingHost].Fingerprint {
			return false
		}
		fingerprint = line[1]
		return true
	})
	data, err := json.Marshal(map[string]any{
		"joining": joining.Name, "keeping": keeping.Name, "fingerprint": fingerprint, "review": review,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rigWork+"/hosts-browser.json", data, 0o600); err != nil {
		t.Fatal(err)
	}
}
