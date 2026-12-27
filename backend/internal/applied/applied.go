// ---
// relationships:
//   implements: menagerie
//   references: workspace
// ---

// Package applied reads what a workspace folder's applied record says of the template
// last applied to it, and gives it a version of that template. The record is Toha's.
// An agent reads it in the folder, and the controller reads the one an agent reports.
package applied

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"
)

// FileName is that of Toha's applied record in a workspace folder.
const FileName = ".toha.json"

// MaxRecord bounds the applied record that is read.
const MaxRecord = 16 << 20

// Record is what a workspace's applied record says of the template applied
// to the workspace's root: the source Toha names the template's repository
// and folder by, the ref it was applied from, and the commit.
type Record struct {
	Source string `json:"source"`
	// Ref is the ref of the template the record names, or "".
	Ref    string `json:"ref,omitempty"`
	Commit string `json:"commit"`
}

// Read reads the application at the root of the workspace folder from
// its applied record. A record that is not a regular file of at most 16 MiB,
// that is not Toha's JSON, or that holds no application at the root, is an
// error; a folder with no record is os.ErrNotExist.
func Read(folder string) (Record, error) {
	path := filepath.Join(folder, FileName)
	info, err := os.Lstat(path)
	if err != nil {
		return Record{}, err
	}
	if !info.Mode().IsRegular() {
		return Record{}, errors.New("the applied record is not a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return Record{}, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, MaxRecord+1))
	if err != nil {
		return Record{}, err
	}
	if len(data) > MaxRecord {
		return Record{}, errors.New("the applied record is larger than 16 MiB")
	}
	return Parse(data)
}

// Parse reads the application at the root of a workspace from the
// content of its applied record. Content that is not Toha's JSON, or that
// holds no application at the root, is an error.
func Parse(data []byte) (Record, error) {
	var record struct {
		Applications []struct {
			Target   string  `json:"target"`
			Template string  `json:"template"`
			Source   string  `json:"source"`
			Commit   *string `json:"commit"`
		} `json:"applications"`
	}
	if err := json.Unmarshal(data, &record); err != nil {
		return Record{}, errors.New("the applied record is not Toha's JSON")
	}
	for _, app := range record.Applications {
		if app.Target != "." || app.Source == "" {
			continue
		}
		applied := Record{Source: app.Source, Ref: refOf(app.Template, app.Source)}
		if app.Commit != nil {
			applied.Commit = *app.Commit
		}
		return applied, nil
	}
	return Record{}, errors.New("the applied record holds no application at the workspace's root")
}

// refOf is the ref in a template's formal name: Toha writes it as the
// source's repository, `@` and the ref, then the source's `#` folder.
func refOf(template, source string) string {
	repository, folder, hasFolder := strings.Cut(source, "#")
	if hasFolder {
		suffix := "#" + folder
		if !strings.HasSuffix(template, suffix) {
			return ""
		}
		template = strings.TrimSuffix(template, suffix)
	}
	ref, ok := strings.CutPrefix(template, repository+"@")
	if !ok {
		return ""
	}
	return ref
}

// Source is the source a workspace folder's applied record names, or "" when
// it has no readable record.
func Source(folder string) string {
	applied, err := Read(folder)
	if err != nil {
		return ""
	}
	return applied.Source
}

// IsCommit says that commit is a full Git object id: 40 or 64 lower-case
// hexadecimal digits.
func IsCommit(commit string) bool {
	if len(commit) != 40 && len(commit) != 64 {
		return false
	}
	for _, c := range commit {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// QuoteLimit bounds the bytes of a record's value a message quotes.
const QuoteLimit = 100

// Quoted quotes a value an applied record names for a message, as a Go
// string literal: its first QuoteLimit bytes, cut at a rune's start, with
// "…" after the closing quote when the value is longer. No value writes a
// line, and none makes a message larger than the bound.
func Quoted(value string) string {
	if len(value) <= QuoteLimit {
		return strconv.Quote(value)
	}
	cut := QuoteLimit
	for cut > 0 && !utf8.RuneStart(value[cut]) {
		cut--
	}
	return strconv.Quote(value[:cut]) + "…"
}

// Version is a version of a template's repository: its numbers as MAJOR.MINOR.PATCH,
// the tag that gives it and that tag's commit.
type Version struct{ Version, Tag, Commit string }

// Template is what an applied record is compared with: a registered template and the
// versions its checks found, in ascending order.
type Template struct {
	ID       string
	Source   string
	Versions []Version
}

// State is what is known of the version last applied to a workspace: the version, ""
// while unknown, and the commit, "" when no record names one.
type State struct{ Version, Commit string }

// VersionError says why an applied record gives a template no version.
type VersionError struct{ Reason string }

func (e *VersionError) Error() string { return e.Reason }

// VersionOf is the version an applied record gives tpl, by the one rule
// every path that takes an applied version from a record follows: the
// record's source must be the template's source and its commit a full Git
// object id, and the version is the template's found version whose tag is
// at that commit; when the record's ref is a version it must be that
// version, and when it is not and several tags share the commit, the
// version is the newest of them. A record that gives none is a
// *VersionError naming why, with the ref and commit quoted.
func VersionOf(rec Record, tpl Template) (Version, error) {
	if rec.Source != tpl.Source {
		return Version{}, &VersionError{Reason: fmt.Sprintf("the record names another template than template %s", tpl.ID)}
	}
	if !IsCommit(rec.Commit) {
		return Version{}, &VersionError{Reason: fmt.Sprintf("the record's commit %s is not a full Git object id", Quoted(rec.Commit))}
	}
	var at []Version
	for _, found := range tpl.Versions {
		if found.Commit == rec.Commit {
			at = append(at, found)
		}
	}
	named, isVersion := ParseVersion(rec.Ref)
	switch {
	case len(at) == 0:
		return Version{}, &VersionError{Reason: fmt.Sprintf("no version tag of template %s that its checks found is at the record's commit %s (ref %s)", tpl.ID, Quoted(rec.Commit), Quoted(rec.Ref))}
	case !isVersion:
		// Found versions are in ascending order: the last is the newest.
		return at[len(at)-1], nil
	}
	for _, found := range at {
		if found.Version == named.String() {
			return found, nil
		}
	}
	return Version{}, &VersionError{Reason: fmt.Sprintf("the record's ref %s names version %s, but the version tag of template %s at its commit %s gives %s", Quoted(rec.Ref), named, tpl.ID, Quoted(rec.Commit), at[len(at)-1].Version)}
}

// Reading is the applied version that every join, import and report
// takes from an applied record of tpl: VersionOf's, at the record's
// commit; else an unknown version with the record's commit, kept only
// when the record names the template's source and a full object id, which
// the template's next version check completes.
func Reading(rec Record, tpl Template) State {
	if found, err := VersionOf(rec, tpl); err == nil {
		return State{Version: found.Version, Commit: rec.Commit}
	}
	if rec.Source == tpl.Source && IsCommit(rec.Commit) {
		return State{Commit: rec.Commit}
	}
	return State{}
}

// Known is what a record of a template with this source says by itself, without the
// versions that the template's checks found: its commit, and the version when its ref is
// one. It is what Reading's answer agrees with as far as both know.
func Known(rec Record, source string) State {
	if rec.Source != source || !IsCommit(rec.Commit) {
		return State{}
	}
	out := State{Commit: rec.Commit}
	if named, ok := ParseVersion(rec.Ref); ok {
		out.Version = named.String()
	}
	return out
}
