package commits

import (
	"context"
	"strings"
	"testing"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/backup"
	"github.com/wyrd-company/menagerie/backend/internal/backup/backuptest"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
)

const sentinel = "sentinel-workspace-repository"

// refusedTokens serves every URL with a token the host refuses; the
// token carries the sentinel.
type refusedTokens struct{}

func (refusedTokens) Serves(string) bool { return true }

func (refusedTokens) Token(context.Context, string) (string, string, error) {
	return "x-access-token", sentinel + "-token", nil
}

// TestABackupRefusedOverHTTPSNamesNeitherTheRepositoryNorTheToken: the
// job's error quotes the push error, which over https is a fixed reason.
func TestABackupRefusedOverHTTPSNamesNeitherTheRepositoryNorTheToken(t *testing.T) {
	f := newFixture(t)
	host := backuptest.NewHTTPS(t, t.TempDir(), "x-access-token", "another-token")
	remote := &backup.Remote{URL: host.URL(sentinel + ".git"), Auth: backup.TokenAuth(refusedTokens{}, nil)}
	options := f.options(f.jobs)
	options.Remote = func(agentprotocol.Assignment) Remote { return remote }
	f.commits = New(options)
	folder := f.workspace(t, "alpha")
	write(t, folder, "new.txt", "new\n")
	job, _, err := f.commits.Start("alpha", "chore: x")
	if err != nil {
		t.Fatal(err)
	}
	snap := wait(t, job)
	if snap.State != jobs.Failed || snap.Error.Kind != KindBackupFailed || !strings.Contains(snap.Error.Message, "did not accept the credentials") {
		t.Fatalf("job %+v %+v", snap, snap.Error)
	}
	host127 := strings.TrimPrefix(host.Server.URL, "https://")
	all, _, _ := job.EventsAfter(0)
	for _, e := range all {
		if strings.Contains(string(e.Data), sentinel) || strings.Contains(string(e.Data), host127) {
			t.Fatalf("event %s names the repository or the token: %s", e.Type, e.Data)
		}
	}
}

// TestABackupToAMalformedURLNamesNoValue: the URL go-git cannot read
// reaches the job's error only as a fixed reason.
func TestABackupToAMalformedURLNamesNoValue(t *testing.T) {
	f := newFixture(t)
	agent := backup.AgentAuth("/nonexistent/ssh-agent.sock")
	remote := &backup.Remote{URL: "https://git.example.invalid/owner/" + sentinel + "%zz"}
	// The token source serves no malformed URL, as the GitHub App does.
	remote.Auth = backup.TokenAuth(servesNothing{}, agent)
	options := f.options(f.jobs)
	options.Remote = func(agentprotocol.Assignment) Remote { return remote }
	f.commits = New(options)
	folder := f.workspace(t, "alpha")
	write(t, folder, "new.txt", "new\n")
	job, _, err := f.commits.Start("alpha", "chore: x")
	if err != nil {
		t.Fatal(err)
	}
	snap := wait(t, job)
	if snap.State != jobs.Failed || snap.Error.Kind != KindBackupFailed || !strings.Contains(snap.Error.Message, "not a valid Git URL") {
		t.Fatalf("job %+v %+v", snap, snap.Error)
	}
	all, _, _ := job.EventsAfter(0)
	for _, e := range all {
		if strings.Contains(string(e.Data), sentinel) {
			t.Fatalf("event %s names the repository: %s", e.Type, e.Data)
		}
	}
}

type servesNothing struct{ refusedTokens }

func (servesNothing) Serves(string) bool { return false }
