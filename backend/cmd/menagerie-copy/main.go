// ---
// relationships:
//   implements: workspace-moves
//   references: [copy-a-moving-workspace-through-the-controller, copy-a-live-workspace-between-hosts]
// ---

// Command menagerie-copy is what runs in the throwaway containers of a move. It runs as root, so
// that it can read and own every file.
//
//	menagerie-copy measure <folder>...
//	menagerie-copy send    <folder> <socket> [checksum]
//	menagerie-copy receive <folder> <socket> [checksum]
//
// measure prints the size and the number of entries of each folder. send and receive are the two
// sides of a copy by rsync, whose bytes go through a Unix socket that the agent listens on. The
// receiving rsync takes this program for its remote shell. The sending one runs the server's
// command that the same options give: it takes no command from the other host.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// socketEnv names the socket to the remote shell, and argsEnv the file that capture writes to.
const (
	socketEnv = "MENAGERIE_COPY_SOCKET"
	argsEnv   = "MENAGERIE_COPY_ARGS"
)

// peer is the host that rsync believes to reach. Nobody looks it up.
const peer = "peer"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "menagerie-copy:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New("name a command: measure, send or receive")
	}
	command, args := args[0], args[1:]
	switch {
	case command == "measure" && len(args) > 0:
		return measure(os.Stdout, args)
	case (command == "send" || command == "receive") && (len(args) == 2 || len(args) == 3 && args[2] == "checksum"):
		if command == "send" {
			return send(args[0], args[1], len(args) == 3)
		}
		return receive(args[0], args[1], len(args) == 3)
	case command == "bridge":
		return bridge()
	case command == "capture":
		return capture(args)
	}
	return fmt.Errorf("%s with %d arguments is no command", command, len(args))
}

// Size is what a folder holds.
type Size struct {
	Bytes int64 `json:"bytes"`
	Files int64 `json:"files"`
}

// measure prints a line of JSON for each folder: the bytes that its files take on the disk, each
// file with several names counted once, and the number of its entries.
func measure(out io.Writer, folders []string) error {
	for _, folder := range folders {
		var size Size
		linked := map[[2]uint64]bool{}
		if err := filepath.WalkDir(folder, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			st, ok := info.Sys().(*syscall.Stat_t)
			if !ok {
				return errors.New("the size of " + path + " cannot be read")
			}
			if path != folder {
				size.Files++
			}
			if !info.IsDir() && st.Nlink > 1 {
				file := [2]uint64{uint64(st.Dev), st.Ino}
				if linked[file] {
					return nil
				}
				linked[file] = true
			}
			size.Bytes += st.Blocks * 512
			return nil
		}); err != nil {
			return err
		}
		if err := json.NewEncoder(out).Encode(size); err != nil {
			return err
		}
	}
	return nil
}

// options are those of both sides of a copy, which must be the same. Times are compared to the
// nanosecond.
func options(checksum bool) []string {
	out := []string{"-aHAXS", "--numeric-ids", "--delete", "--modify-window=-1"}
	if checksum {
		out = append(out, "--checksum")
	}
	return out
}

func remoteShell(command string) (string, error) {
	self, err := os.Executable()
	return self + " " + command, err
}

// inside names a folder's content to rsync.
func inside(folder string) string { return strings.TrimRight(folder, "/") + "/" }

// send becomes the server that the receiving rsync asks for, with the socket for its input and
// output.
func send(folder, socket string, checksum bool) error {
	rsync, err := exec.LookPath("rsync")
	if err != nil {
		return err
	}
	args, err := serverArgs(rsync, folder, checksum)
	if err != nil {
		return err
	}
	conn, err := net.Dial("unix", socket)
	if err != nil {
		return err
	}
	file, err := conn.(*net.UnixConn).File()
	if err != nil {
		return err
	}
	for _, std := range []int{0, 1} {
		if err := unix.Dup3(int(file.Fd()), std, 0); err != nil {
			return err
		}
	}
	_ = file.Close()
	_ = conn.Close()
	return syscall.Exec(rsync, args, os.Environ())
}

// serverArgs are the arguments with which an rsync of this version, given the options of the
// receiving side, starts its server: it is run with a remote shell that notes them.
func serverArgs(rsync, folder string, checksum bool) ([]string, error) {
	scratch, err := os.MkdirTemp("", "menagerie-copy-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(scratch)
	noted := filepath.Join(scratch, "args")
	shell, err := remoteShell("capture")
	if err != nil {
		return nil, err
	}
	command := exec.Command(rsync, append(options(checksum), "-e", shell, peer+":"+inside(folder), filepath.Join(scratch, "to"))...)
	command.Env = append(os.Environ(), argsEnv+"="+noted)
	said, _ := command.CombinedOutput() // It always fails: nobody answers it.
	raw, err := os.ReadFile(noted)
	if err != nil {
		return nil, fmt.Errorf("rsync does not say how it starts its server: %s", bytes.TrimSpace(said))
	}
	args := strings.Split(string(raw), "\x00")
	if len(args) < 4 || args[0] != "rsync" || args[1] != "--server" || args[2] != "--sender" || args[len(args)-1] != inside(folder) {
		return nil, fmt.Errorf("rsync starts its server in a way that is not known here: %q", args)
	}
	return args, nil
}

// capture is the remote shell of serverArgs. Its first argument is the host.
func capture(args []string) error {
	if len(args) < 2 {
		return errors.New("rsync gave no command")
	}
	if err := os.WriteFile(os.Getenv(argsEnv), []byte(strings.Join(args[1:], "\x00")), 0o600); err != nil {
		return err
	}
	return errors.New("noted")
}

// receive makes the folder equal to the one at the other side, and returns once the disk has it.
func receive(folder, socket string, checksum bool) error {
	shell, err := remoteShell("bridge")
	if err != nil {
		return err
	}
	command := exec.CommandContext(context.Background(), "rsync", append(options(checksum), "--info=progress2", "-e", shell, peer+":"+inside(folder), inside(folder))...)
	command.Env = append(os.Environ(), socketEnv+"="+socket)
	command.Stdout, command.Stderr = os.Stdout, os.Stderr
	if err := command.Run(); err != nil {
		return fmt.Errorf("rsync: %w", err)
	}
	at, err := os.Open(folder)
	if err != nil {
		return err
	}
	defer at.Close()
	if err := unix.Syncfs(int(at.Fd())); err != nil {
		return fmt.Errorf("write the copy to the disk: %w", err)
	}
	return nil
}

// bridge is rsync's remote shell: it joins its input and output to the socket. rsync gives it
// pipes that do not block, which a file of os would not wait for unless it is told.
func bridge() error {
	conn, err := net.Dial("unix", os.Getenv(socketEnv))
	if err != nil {
		return err
	}
	socket := conn.(*net.UnixConn)
	defer socket.Close()
	files := [2]*os.File{}
	for fd := range files {
		if err := unix.SetNonblock(fd, true); err != nil {
			return err
		}
		files[fd] = os.NewFile(uintptr(fd), "rsync")
	}
	go func() {
		// rsync keeps its end open until this program has ended, so nobody waits for this.
		if _, err := io.Copy(socket, files[0]); err == nil {
			_ = socket.CloseWrite()
		}
	}()
	// Once the other side has said all, nothing is left for it to hear.
	_, err = io.Copy(files[1], socket)
	return err
}
