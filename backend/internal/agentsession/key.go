// ---
// relationships:
//   implements: controller-and-agents
//   references: connect-agents-over-ssh
// ---

package agentsession

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/crypto/ssh"
)

// The files of the two keys in Menagerie's data volume, beside its databases. A process has
// the one of each role that it has.
const (
	ControllerKeyPath = "/var/lib/menagerie/state/controller-key"
	AgentKeyPath      = "/var/lib/menagerie/state/agent-key"
)

// LoadOrCreateKey returns the Ed25519 key in the file at path: the agent's own
// key, or the controller's host key. Without the file it generates a key and
// writes it there, for its owner alone, and created is true. A file that holds
// no key, or cannot be read, is an error that names it, and is kept: another key in its
// place would be one that nobody on the other side knows. So is a link to a file that is not
// there, as when the mount with the key is missing.
func LoadOrCreateKey(path string) (key ssh.Signer, created bool, err error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		if _, there := os.Lstat(path); !errors.Is(there, fs.ErrNotExist) {
			return nil, false, fmt.Errorf("SSH key: %s is there, and leads to no file: %w", path, err)
		}
		created = true
		data, err = createKey(path)
	}
	if err != nil {
		return nil, false, fmt.Errorf("SSH key: %w", err)
	}
	key, err = ssh.ParsePrivateKey(data)
	if err != nil {
		return nil, false, fmt.Errorf("SSH key: %s holds no private key", path)
	}
	return key, created, nil
}

// Enroll gives an agent's dial the key in the file at path, which it makes at the first start.
// The log says the key's fingerprint at each start: a manager compares it with that of the
// key that the controller shows as pending before they approve it.
func Enroll(d SSH, path string, logf func(format string, args ...any)) (SSH, error) {
	key, created, err := LoadOrCreateKey(path)
	if err != nil {
		return d, err
	}
	d.Key = key
	how := "has"
	if created {
		how = "made"
	}
	logf("menagerie: this host %s the key %s, which a manager has to approve once for the host %s", how, ssh.FingerprintSHA256(key.PublicKey()), d.Name)
	return d, nil
}

// createKey writes a new key to path. The file appears whole or not at all.
func createKey(path string) ([]byte, error) {
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	block, err := ssh.MarshalPrivateKey(private, "menagerie")
	if err != nil {
		return nil, err
	}
	data := pem.EncodeToMemory(block)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	// CreateTemp gives the file to its owner alone.
	file, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	_, err = file.Write(data)
	if err := errors.Join(err, file.Sync(), file.Close()); err != nil {
		return nil, err
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return nil, err
	}
	// Someone reads the fingerprint now and relies on it, so the name has to last too.
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	return data, errors.Join(dir.Sync(), dir.Close())
}
