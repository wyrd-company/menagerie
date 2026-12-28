// ---
// relationships:
//   implements: [menagerie, choose-a-credential-per-backup-repository]
// ---

// Package credential names what a Git connection authenticates with. The
// controller stores it and an agent uses it.
package credential

// Credential is a GitHub App by its configured name, or an SSH key by its public
// key in authorized-keys form with no comment. The zero Credential is that of a
// registration from an earlier release, whose URL chooses it.
type Credential struct {
	App string
	Key string
}

// IsZero reports whether c names no credential.
func (c Credential) IsZero() bool { return c == Credential{} }
