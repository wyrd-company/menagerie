package agentsession

import (
	"context"
	"io"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/crypto/ssh"
)

// These tests have more connections than a controller expects of its hosts.

// silent opens a connection that says nothing, and returns what is closed once the
// controller has closed it.
func (m *memory) silent(t *testing.T) (closed <-chan struct{}) {
	t.Helper()
	conn, err := m.dial(t.Context(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(io.Discard, conn)
	}()
	return done
}

func isClosed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

// TestStrangersKeepNoAgentOut opens as many connections as can wait and says nothing on
// them. The next one gets in, and the one that came first is closed for it. An agent that
// is approved is no stranger any more: it neither is closed nor takes a place.
func TestStrangersKeepNoAgentOut(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := newRig(t)
		network := newMemory()
		go func() { _ = c.Serve(network) }()
		dial := func(host string) *peer {
			t.Helper()
			p := dialPeer(t, SSH{HostKey: ssh.FingerprintSHA256(c.opts.HostKey.PublicKey()), Name: host, Key: newKey(t), dial: network.dial}.Dial)
			p.send(helloText)
			p.expect(welcomeText)
			return p
		}
		dial(testHost)
		var waiting []<-chan struct{}
		for range 64 {
			waiting = append(waiting, network.silent(t))
			synctest.Wait()
		}
		for i, c := range waiting {
			if isClosed(c) {
				t.Fatalf("connection %d of 64 was closed", i+1)
			}
		}
		dial("host-b")
		synctest.Wait()
		for i, c := range waiting {
			if first := i == 0; isClosed(c) != first {
				t.Errorf("after one more, connection %d is closed: %t", i+1, isClosed(c))
			}
		}
		if got := c.Hosts(); len(got) != 2 {
			t.Errorf("the hosts with a session are %q", got)
		}
		// host-b gave its place back, so one more stranger closes nobody.
		network.silent(t)
		synctest.Wait()
		if isClosed(waiting[1]) {
			t.Error("an agent that is approved takes a place among the strangers")
		}
	})
}

// TestAStrangerThatGoesLeavesItsPlace lets each connection end by itself.
func TestAStrangerThatGoesLeavesItsPlace(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := newRig(t)
		network := newMemory()
		go func() { _ = c.Serve(network) }()
		first := network.silent(t)
		synctest.Wait()
		for range 200 {
			conn, err := network.dial(t.Context(), "", "")
			if err != nil {
				t.Fatal(err)
			}
			_ = conn.Close()
			synctest.Wait()
		}
		if isClosed(first) {
			t.Error("connections that are gone still take a place")
		}
	})
}

// TestTwoAgentsWithOneKeyDoNotReplaceEachOtherAllTheTime has two agents of one host, as when
// a data volume was copied. Each session ends the other's, and each agent dials again, but
// after a wait that grows to a minute.
func TestTwoAgentsWithOneKeyDoNotReplaceEachOtherAllTheTime(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, over transport) {
		c := newRig(t)
		var mu sync.Mutex
		var dials []time.Duration
		began := time.Now()
		ctx, stop := context.WithCancel(context.Background())
		var running sync.WaitGroup
		for range 2 {
			dial := over.dial(t, c.Controller, testHost)
			running.Go(func() {
				Run(ctx, AgentOptions{Hello: testHello, Dial: func(ctx context.Context) (io.ReadWriteCloser, error) {
					mu.Lock()
					dials = append(dials, time.Since(began))
					mu.Unlock()
					return dial(ctx)
				}})
			})
		}
		time.Sleep(time.Hour)
		mu.Lock()
		// Each agent dials 7 times in its first minute, and once in each minute from then on.
		if most := 2 * (7 + 60); len(dials) > most {
			t.Errorf("the two dialed %d times in an hour, not %d at most: %v", len(dials), most, dials[:20])
		}
		if last := len(dials) - 1; time.Hour-dials[last] > 2*time.Minute {
			t.Errorf("nobody dialed after %v", dials[last])
		}
		mu.Unlock()
		stop()
		running.Wait()
	})
}

// TestAnAgentDialsAtOnceAfterAnotherEnd has sessions that ended otherwise.
func TestAnAgentDialsAtOnceAfterAnotherEnd(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, over transport) {
		c := newRig(t)
		ctx, stop := context.WithCancel(context.Background())
		dial := over.dial(t, c.Controller, testHost)
		var last io.Closer
		var dialed []time.Time
		done := make(chan struct{})
		go func() {
			defer close(done)
			Run(ctx, AgentOptions{Hello: testHello, Dial: func(ctx context.Context) (io.ReadWriteCloser, error) {
				dialed = append(dialed, time.Now())
				conn, err := dial(ctx)
				last = conn
				return conn, err
			}})
		}()
		for range 5 {
			synctest.Wait()
			time.Sleep(time.Minute)
			_ = last.Close()
			time.Sleep(designFirstWait)
		}
		synctest.Wait()
		stop()
		<-done
		if len(dialed) != 6 {
			t.Errorf("it dialed %d times after 5 connections that were lost: %v", len(dialed), dialed)
		}
	})
}
