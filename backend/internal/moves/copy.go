// ---
// relationships:
//   implements: workspace-moves
//   references: [copy-a-moving-workspace-through-the-controller, copy-a-live-workspace-between-hosts]
// ---

package moves

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/docker/docker/api/types/mount"

	"github.com/wyrd-company/menagerie/backend/internal/agentprotocol"
	"github.com/wyrd-company/menagerie/backend/internal/jobs"
	"github.com/wyrd-company/menagerie/backend/internal/throwaway"
)

const (
	// program is menagerie-copy in Menagerie's own image.
	program = "/usr/local/bin/menagerie-copy"
	// copied is where a container has what is copied, and joint where it has the socket.
	copied = "/copy"
	joint  = "/copy-socket"
	root   = "0:0"
)

// copies is one side of the copy of the folder or of a volume.
func (m *Moves) copies(_ context.Context, command agentprotocol.StartJob) (jobs.Runner, error) {
	with, ok := command.Parameters.(agentprotocol.MoveCopyParameters)
	if !ok {
		return nil, fmt.Errorf("a %s with parameters of another operation", command.Operation)
	}
	j, err := m.job(command, agentprotocol.MoveParameters{Side: with.Side, Volumes: with.Volumes, Bytes: with.Bytes})
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, run *jobs.Run) error {
		j.Run = run
		if with.Side == agentprotocol.SideSource {
			return ends(ctx, m.send(ctx, &j, with))
		}
		return ends(ctx, m.receive(ctx, &j, with))
	}, nil
}

// send copies the folder or a volume of a workspace that this host holds, and fails when anything
// else could have written to it.
func (m *Moves) send(ctx context.Context, j *job, with agentprotocol.MoveCopyParameters) error {
	if err := j.Phase("copy"); err != nil {
		return err
	}
	if _, err := m.holds(ctx, j, agentprotocol.SideSource); err != nil {
		return err
	}
	unused := func() error {
		if err := m.stopped(ctx, j); err != nil {
			return err
		}
		refusals, err := m.inUse(ctx, j.folder, with.Volume, j)
		if err == nil && len(refusals) > 0 {
			err = fails(refusals[0].Kind, "%s", refusals[0].Message)
		}
		return err
	}
	if err := unused(); err != nil {
		return err
	}
	if err := m.carry(ctx, j, "send", with); err != nil {
		return err
	}
	return unused()
}

// receive makes this host's copy of the folder or of a volume equal to the source's.
func (m *Moves) receive(ctx context.Context, j *job, with agentprotocol.MoveCopyParameters) error {
	if err := j.Phase("copy"); err != nil {
		return err
	}
	if err := m.stopped(ctx, j); err != nil {
		return err
	}
	var volumes map[string]string
	if with.Volume != nil {
		if err := m.isCopy(ctx, j); err != nil {
			return err
		}
		if refusal, err := m.volumeTaken(ctx, j.name, j.folder, *with.Volume, j); err != nil {
			return err
		} else if refusal != nil {
			return fails(refusal.Kind, "%s", refusal.Message)
		}
		if err := m.opts.Runtime.MakeVolume(ctx, *with.Volume, j.name); err != nil {
			return err
		}
		is, err := m.opts.Runtime.Volume(ctx, *with.Volume)
		if err != nil || is == nil {
			return fmt.Errorf("the volume %s is not there: %w", *with.Volume, cmp.Or(err, os.ErrNotExist))
		}
		volumes = map[string]string{*with.Volume: is.Made}
	}
	if err := j.MakeCopy(ctx, j.move, with.Bytes, volumes); err != nil {
		return err
	}
	if err := m.carry(ctx, j, "receive", with); err != nil {
		return err
	}
	part := ""
	if with.Volume != nil {
		part = *with.Volume
	}
	return m.opts.Data.Copied(ctx, j.name, j.move, part)
}

// carry runs one side of rsync in a container, and joins it to the stream that the controller joins
// to the other host's.
func (m *Moves) carry(ctx context.Context, j *job, side string, with agentprotocol.MoveCopyParameters) (err error) {
	image, err := m.opts.Image(ctx)
	if err != nil {
		return err
	}
	what := mount.Mount{Type: mount.TypeBind, Source: j.folder, Target: copied, ReadOnly: side == "send"}
	if with.Volume != nil {
		what.Type, what.Source = mount.TypeVolume, *with.Volume
		what.VolumeOptions = &mount.VolumeOptions{NoCopy: true}
		j.log("copying volume %s", *with.Volume)
	} else {
		j.log("copying the folder of %s", j.name)
	}
	folder, remove, err := m.scratch("copy", with.CopyID)
	if err != nil {
		return err
	}
	defer remove()
	socket, err := listen(folder)
	if err != nil {
		return err
	}
	defer socket.Close()
	if err := j.Here(); err != nil {
		return err
	}
	argv := []string{program, side, copied, joint + "/s"}
	if with.Checksum {
		argv = append(argv, "checksum")
	}
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	joined := make(chan struct{})
	var cut bool
	go func() {
		defer close(joined)
		var err error
		if cut, err = m.join(ctx, socket, with.CopyID); err != nil {
			stop(&jobs.Failure{Kind: agentprotocol.KindCopyEnded, Err: err})
		}
	}()
	said := &tail{to: j.Log("copy: ")}
	out := io.Writer(io.Discard)
	if side == "receive" {
		out = &meter{j: j, total: with.Bytes, every: progressEvery}
	}
	began := time.Now()
	code, err := m.opts.Containers.Run(ctx, throwaway.Command{
		Kind: throwaway.KindMove, Job: j.JobID(), Image: image, User: root, Dir: "/", Argv: argv,
		Mounts: []mount.Mount{what, {Type: mount.TypeBind, Source: folder, Target: joint}},
		Stdout: out, Stderr: said, Log: j.Log(""),
	})
	_ = socket.Close()
	cause := context.Cause(ctx)
	if cause != nil || err != nil {
		stop(err)
	}
	drained := time.NewTimer(drainLimit)
	defer drained.Stop()
	select {
	case <-joined:
	case <-drained.C:
		stop(errNotHeard)
		<-joined
		if cause == nil && err == nil && code == 0 {
			cause = &jobs.Failure{Kind: agentprotocol.KindCopyEnded, Err: errNotHeard}
		}
	}
	switch {
	case cause != nil:
		err = fails(kindOf(cause), "the copy was interrupted: %w", cause)
	case err == nil && code != 0 && cut:
		// What rsync says of a stream that ended is not why it did.
		err = fails(agentprotocol.KindCopyEnded, "the other side ended the copy: %s", said.last())
	case err == nil && code != 0:
		err = fails(KindCopyFailed, "the copy failed with code %d: %s", code, said.last())
	}
	if err != nil {
		return err
	}
	if m, ok := out.(*meter); ok {
		m.done()
	}
	j.log("copied in %s", time.Since(began).Round(time.Second))
	return j.Here()
}

// listen makes the socket s in a folder. A socket's path can only be about 100 bytes long, and that
// of the workspace root can be longer, so it is reached through the open folder.
func listen(folder string) (net.Listener, error) {
	at, err := os.Open(folder)
	if err != nil {
		return nil, err
	}
	defer at.Close()
	socket, err := net.ListenUnix("unix", &net.UnixAddr{Net: "unix", Name: fmt.Sprintf("/proc/self/fd/%d/s", at.Fd())})
	if err != nil {
		return nil, fmt.Errorf("open the socket of the copy: %w", err)
	}
	// Its folder is removed as a whole.
	socket.SetUnlinkOnClose(false)
	return socket, nil
}

// drainLimit is how long the last bytes of a container that has ended may take to the controller. They
// are few: what it and the streams have in their buffers.
const drainLimit = time.Minute

var errNotHeard = errors.New("the other side did not take the last of the copy")

// kindOf is the kind that why a copy was stopped has.
func kindOf(cause error) string {
	var failure *jobs.Failure
	if errors.As(cause, &failure) {
		return failure.Kind
	}
	return KindCopyFailed
}

// join carries bytes between the one connection of the container and this host's side of the copy,
// until the container has closed it or ctx ends. cut says that the other side ended first.
func (m *Moves) join(ctx context.Context, socket net.Listener, id string) (cut bool, err error) {
	defer context.AfterFunc(ctx, func() { _ = socket.Close() })()
	inside, err := socket.Accept()
	if err != nil {
		return false, nil // The container ended without it, and says why.
	}
	defer inside.Close()
	stream, err := m.opts.OpenCopy(ctx, id)
	if err != nil {
		return false, err
	}
	defer stream.Close()
	defer context.AfterFunc(ctx, func() { _, _ = inside.Close(), stream.Close() })()
	var first firstEnd
	container, other := first.of(inside, containerEnded), first.of(stream, streamEnded)
	var wg sync.WaitGroup
	wg.Go(func() {
		// When the other host says no more, the container has to hear it.
		if _, err := io.CopyBuffer(container, other, make([]byte, 256<<10)); err != nil && first.is.Load() == containerEnded {
			// It is gone, so what it said last helps nobody, and the other host may not listen.
			_ = stream.Close()
		}
		_ = inside.(*net.UnixConn).CloseWrite()
	})
	_, _ = io.CopyBuffer(other, container, make([]byte, 256<<10))
	// The container has said all, or nobody hears it any more.
	_ = stream.CloseWrite()
	_ = stream.Close()
	wg.Wait()
	return first.is.Load() == streamEnded, nil
}

// firstEnd notes which end of a copy ended first: the first of which a read or a write fails.
type firstEnd struct{ is atomic.Int32 }

const (
	containerEnded int32 = iota + 1
	streamEnded
)

func (f *firstEnd) of(end io.ReadWriter, who int32) io.ReadWriter { return &noting{end, f, who} }

type noting struct {
	end   io.ReadWriter
	first *firstEnd
	who   int32
}

func (n *noting) note(err error) {
	if err != nil {
		n.first.is.CompareAndSwap(0, n.who)
	}
}

func (n *noting) Read(p []byte) (int, error) {
	read, err := n.end.Read(p)
	n.note(err)
	return read, err
}

func (n *noting) Write(p []byte) (int, error) {
	written, err := n.end.Write(p)
	n.note(err)
	return written, err
}

// tail passes on what a program says of its errors, and keeps the last of it.
type tail struct {
	to   io.Writer
	kept []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.kept = append(t.kept, p...)
	if over := len(t.kept) - 2000; over > 0 {
		t.kept = t.kept[over:]
	}
	return t.to.Write(p)
}

func (t *tail) last() string {
	lines := strings.Split(strings.TrimSpace(string(t.kept)), "\n")
	return strings.Join(lines[max(0, len(lines)-3):], "; ")
}

// progressEvery is the time between two events that say how far a copy is.
const progressEvery = 5 * time.Second

// meter reads how far rsync is and tells it in the job's events.
type meter struct {
	j     *job
	total int64
	every time.Duration

	line []byte
	told time.Time
	last agentprotocol.Progress
}

func (m *meter) Write(p []byte) (int, error) {
	for _, b := range p {
		if b != '\r' && b != '\n' {
			m.line = append(m.line, b)
			continue
		}
		if now, ok := progress(string(m.line), m.total); ok {
			if m.last = now; time.Since(m.told) >= m.every {
				m.tell()
			}
		}
		m.line = m.line[:0]
	}
	return len(p), nil
}

func (m *meter) tell() {
	m.told = time.Now()
	raw, err := json.Marshal(m.last)
	if err == nil {
		_ = m.j.Emit(agentprotocol.EventProgress, raw)
	}
}

func (m *meter) done() {
	m.last.Percent = 100
	m.tell()
}

var progressLine = regexp.MustCompile(`^\s*([0-9,]+)\s+([0-9]+)%\s.*?(?:\(xfr#\d+, (ir|to)-chk=\d+/\d+\))?\s*$`)

// progress reads a line of rsync's --info=progress2. Its share is of what it has listed so far,
// which is all only once it says to-chk. Before that the share is of what the plan measured.
func progress(line string, total int64) (out agentprotocol.Progress, ok bool) {
	found := progressLine.FindStringSubmatch(line)
	if found == nil {
		return out, false
	}
	out.Bytes, _ = strconv.ParseInt(strings.ReplaceAll(found[1], ",", ""), 10, 64)
	if found[3] == "to" {
		out.Percent, _ = strconv.Atoi(found[2])
	} else if total > 0 {
		out.Percent = int(out.Bytes * 100 / total)
	}
	out.Percent = min(out.Percent, 99)
	return out, true
}

// size is what menagerie-copy measures of a folder.
type size struct {
	Bytes int64 `json:"bytes"`
	Files int64 `json:"files"`
}

// measure is the size of the folder and of each volume, in this order.
func (m *Moves) measure(ctx context.Context, id, folder string, volumes []string) ([]size, error) {
	image, err := m.opts.Image(ctx)
	if err != nil {
		return nil, err
	}
	argv := []string{program, "measure"}
	var mounts []mount.Mount
	add := func(what mount.Mount) {
		what.Target, what.ReadOnly = fmt.Sprintf("%s/%d", copied, len(mounts)), true
		mounts, argv = append(mounts, what), append(argv, what.Target)
	}
	add(mount.Mount{Type: mount.TypeBind, Source: folder})
	for _, volume := range volumes {
		add(mount.Mount{Type: mount.TypeVolume, Source: volume, VolumeOptions: &mount.VolumeOptions{NoCopy: true}})
	}
	var out bytes.Buffer
	said := &tail{to: io.Discard}
	code, err := m.opts.Containers.Run(ctx, throwaway.Command{Kind: throwaway.KindMove, Job: id, Image: image, User: root, Dir: "/", Argv: argv, Mounts: mounts, Stdout: &out, Stderr: said})
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, errors.New(said.last())
	}
	sizes := make([]size, len(mounts))
	from := json.NewDecoder(&out)
	for i := range sizes {
		if err := from.Decode(&sizes[i]); err != nil {
			return nil, fmt.Errorf("read the sizes: %w", err)
		}
	}
	return sizes, nil
}
