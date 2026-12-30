// ---
// relationships:
//   validates: workspace-moves
// ---

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// TestMain lets the test binary be the program, also as rsync's remote shell.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "measure", "send", "receive", "bridge", "capture":
			main()
			return
		}
	}
	os.Exit(m.Run())
}

func needsRsync(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("rsync"); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("rsync is not installed")
		}
		t.Skip("rsync is not installed")
	}
}

// copyFolder runs both sides of a copy, joined as two agents and a controller join them, and cuts
// the connection after limit bytes unless it is 0.
func copyFolder(t *testing.T, from, to string, limit int64, more ...string) (string, error) {
	t.Helper()
	scratch := t.TempDir()
	listen := func(name string) (string, net.Listener) {
		path := filepath.Join(scratch, name)
		l, err := net.Listen("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = l.Close() })
		return path, l
	}
	sends, sending := listen("send")
	receives, receiving := listen("receive")
	go func() {
		a, err := sending.Accept()
		if err != nil {
			return
		}
		b, err := receiving.Accept()
		if err != nil {
			return
		}
		carry := func(to, from net.Conn, limit int64) {
			if limit > 0 {
				_, _ = io.CopyN(to, from, limit)
				_ = to.Close()
				_ = from.Close()
				return
			}
			_, _ = io.Copy(to, from)
			_ = to.(*net.UnixConn).CloseWrite()
		}
		go carry(a, b, 0)
		carry(b, a, limit)
	}()
	var said together
	sender := exec.Command(os.Args[0], append([]string{"send", from, sends}, more...)...)
	receiver := exec.Command(os.Args[0], append([]string{"receive", to, receives}, more...)...)
	sender.Stderr, receiver.Stderr, receiver.Stdout = &said, &said, &said
	if err := errors.Join(sender.Start(), receiver.Start()); err != nil {
		t.Fatal(err)
	}
	// The agent of a side that fails ends the other one.
	ended := make(chan error, 2)
	for _, side := range []*exec.Cmd{sender, receiver} {
		go func() {
			err := side.Wait()
			if err != nil {
				_, _ = sending.Close(), receiving.Close()
				_ = receiver.Process.Kill()
				_ = sender.Process.Kill()
			}
			ended <- err
		}()
	}
	err := errors.Join(<-ended, <-ended)
	return said.String(), err
}

// together is written to by both sides.
type together struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *together) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *together) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// tree lists what a folder holds, with everything that a copy is to keep.
func tree(t *testing.T, folder string) string {
	t.Helper()
	var out strings.Builder
	names := map[uint64]string{}
	if err := filepath.Walk(folder, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(folder, path)
		var st unix.Stat_t
		if err := unix.Lstat(path, &st); err != nil {
			return err
		}
		content := ""
		if info.Mode().IsRegular() {
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			content = string(raw)
			if len(content) > 100 {
				content = fmt.Sprintf("%d bytes", len(content))
			}
		} else if info.Mode()&os.ModeSymlink != 0 {
			content, _ = os.Readlink(path)
		}
		first := names[st.Ino]
		if first == "" {
			names[st.Ino] = rel
		}
		value := make([]byte, 100)
		n, _ := unix.Lgetxattr(path, "user.note", value)
		fmt.Fprintf(&out, "%s %s %d:%d %s %q link=%s xattr=%q\n", rel, info.Mode(), st.Uid, st.Gid, info.ModTime().UTC().Format(time.RFC3339Nano), content, first, value[:max(n, 0)])
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func sample(t *testing.T) string {
	t.Helper()
	from := filepath.Join(t.TempDir(), "from")
	write(t, filepath.Join(from, "a/repository/file"), "content")
	write(t, filepath.Join(from, "big"), strings.Repeat("0123456789abcdef", 1<<18))
	write(t, filepath.Join(from, "café/my file"), "x")
	if err := os.Symlink("a/repository/file", filepath.Join(from, "symlink")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(from, "a/repository/file"), filepath.Join(from, "hardlink")); err != nil {
		t.Fatal(err)
	}
	if err := unix.Setxattr(filepath.Join(from, "café/my file"), "user.note", []byte("kept"), 0); err != nil {
		t.Logf("this file system has no extended attributes: %v", err)
	}
	if err := os.Chmod(filepath.Join(from, "a/repository/file"), 0o4750); err != nil {
		t.Fatal(err)
	}
	return from
}

func TestACopyIsEqual(t *testing.T) {
	needsRsync(t)
	from, to := sample(t), filepath.Join(t.TempDir(), "to")
	write(t, filepath.Join(to, "left/over"), "of an earlier copy")
	if said, err := copyFolder(t, from, to, 0); err != nil {
		t.Fatalf("%v\n%s", err, said)
	} else if !strings.Contains(said, "99%") {
		t.Errorf("the copy does not say how far it is: %q", said)
	}
	if want, got := tree(t, from), tree(t, to); got != want {
		t.Errorf("the copy is\n%snot\n%s", got, want)
	}
}

// TestAChangeWithTheSameSizeAndTime needs the content to be read.
func TestAChangeWithTheSameSizeAndTimeIsCopied(t *testing.T) {
	needsRsync(t)
	from, to := sample(t), filepath.Join(t.TempDir(), "to")
	write(t, filepath.Join(to, "x"), "")
	if said, err := copyFolder(t, from, to, 0); err != nil {
		t.Fatalf("%v\n%s", err, said)
	}
	changed := filepath.Join(from, "a/repository/file")
	info, err := os.Stat(changed)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(changed, []byte("CONTENT"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(changed, time.Time{}, info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if said, err := copyFolder(t, from, to, 0, "checksum"); err != nil {
		t.Fatalf("%v\n%s", err, said)
	}
	if want, got := tree(t, from), tree(t, to); got != want {
		t.Errorf("the copy is\n%snot\n%s", got, want)
	}
}

func TestACopyThatIsCutFailsAndGoesOnLater(t *testing.T) {
	needsRsync(t)
	from, to := sample(t), filepath.Join(t.TempDir(), "to")
	write(t, filepath.Join(to, "x"), "")
	if said, err := copyFolder(t, from, to, 1<<20); err == nil {
		t.Fatalf("a copy that was cut succeeded: %s", said)
	}
	if said, err := copyFolder(t, from, to, 0, "checksum"); err != nil {
		t.Fatalf("%v\n%s", err, said)
	}
	if want, got := tree(t, from), tree(t, to); got != want {
		t.Errorf("the copy is\n%snot\n%s", got, want)
	}
}

func TestMeasure(t *testing.T) {
	folder := t.TempDir()
	write(t, filepath.Join(folder, "a/file"), strings.Repeat("x", 1<<20))
	if err := os.Link(filepath.Join(folder, "a/file"), filepath.Join(folder, "again")); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := measure(&out, []string{folder, t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	var first, second Size
	from := json.NewDecoder(&out)
	if err := from.Decode(&first); err != nil {
		t.Fatal(err)
	}
	if err := from.Decode(&second); err != nil {
		t.Fatal(err)
	}
	if first.Files != 3 || first.Bytes < 1<<20 || first.Bytes > 1<<20+1<<16 || second.Files != 0 {
		t.Errorf("measured %+v and %+v", first, second)
	}
	if err := measure(io.Discard, []string{filepath.Join(folder, "none")}); err == nil {
		t.Error("a folder that is not there has a size")
	}
}
