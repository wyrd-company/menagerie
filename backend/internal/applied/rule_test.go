package applied

import (
	"errors"
	"strings"
	"testing"
)

// kit is the source of a template.
const kit = "gh:example-org/kit"

// One rule gives the version of a record: of the template's source, at a
// full commit id, the found version whose tag is at that commit, the ref's
// when the ref is a version, else the newest of the tags there.
func TestOneRuleGivesTheVersionOfARecord(t *testing.T) {
	a, b, c := "a000000000000000000000000000000000000000", "b000000000000000000000000000000000000000", "c000000000000000000000000000000000000000"
	sha256 := strings.Repeat("ab", 32)
	tpl := Template{ID: "kit", Source: kit, Versions: []Version{
		{Version: "1.0.0", Tag: "1.0.0", Commit: a}, {Version: "1.0.1", Tag: "1.0.1", Commit: a},
		{Version: "1.1.0", Tag: "v1.1.0", Commit: b}, {Version: "2.0.0", Tag: "2.0.0", Commit: sha256},
	}}
	for _, tc := range []struct {
		name, source, ref, commit string
		version                   string
		// join is what a join takes when the rule gives no version.
		join  State
		names []string
	}{
		{name: "the ref's version", ref: "1.0.0", commit: a, version: "1.0.0"},
		{name: "the other tag at that commit", ref: "1.0.1", commit: a, version: "1.0.1"},
		{name: "a branch takes the newest tag there", ref: "main", commit: a, version: "1.0.1"},
		{name: "a v-prefixed tag", ref: "v1.1.0", commit: b, version: "1.1.0"},
		{name: "a plain ref of a v-prefixed tag", ref: "1.1.0", commit: b, version: "1.1.0"},
		{name: "a SHA-256 commit", ref: "2.0.0", commit: sha256, version: "2.0.0"},
		{name: "a version no tag gives at that commit", ref: "8.0.0", commit: a,
			join: State{Commit: a}, names: []string{`"8.0.0"`, "version 8.0.0", "gives 1.0.1"}},
		{name: "a found tag at another commit", ref: "1.1.0", commit: a,
			join: State{Commit: a}, names: []string{`"1.1.0"`, a}},
		{name: "a branch at an untagged commit", ref: "main", commit: c,
			join: State{Commit: c}, names: []string{"no version tag", c, `"main"`}},
		{name: "a version at an untagged commit", ref: "v9.9.9", commit: c,
			join: State{Commit: c}, names: []string{"no version tag", c}},
		{name: "another source", source: "gh:example-org/other", ref: "1.0.0", commit: a,
			names: []string{"another template"}},
		{name: "no commit", ref: "1.0.0", commit: "", names: []string{`""`, "full Git object id"}},
		{name: "a short commit", ref: "1.0.0", commit: a[:12], names: []string{"full Git object id"}},
		{name: "an upper-case commit", ref: "1.0.0", commit: strings.ToUpper(a), names: []string{"full Git object id"}},
		{name: "a commit holding a line", ref: "1.0.0", commit: "not-a-commit\nfake console line", names: []string{`"not-a-commit\nfake console line"`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := kit
			if tc.source != "" {
				source = tc.source
			}
			rec := Record{Source: source, Ref: tc.ref, Commit: tc.commit}
			found, err := VersionOf(rec, tpl)
			joined := Reading(rec, tpl)
			if tc.version != "" {
				if err != nil || found.Version != tc.version || found.Commit != tc.commit {
					t.Fatalf("the rule gave %+v %v, want version %s at the record's commit", found, err, tc.version)
				}
				if joined != (State{Version: tc.version, Commit: tc.commit}) {
					t.Fatalf("a join took %+v, want version %s at the record's commit", joined, tc.version)
				}
				return
			}
			var refused *VersionError
			if !errors.As(err, &refused) {
				t.Fatalf("the rule gave %+v %v, want no version", found, err)
			}
			for _, named := range tc.names {
				if !strings.Contains(err.Error(), named) {
					t.Errorf("the refusal does not name %s: %v", named, err)
				}
			}
			// The ref and commit are quoted: no value writes a line.
			if strings.ContainsRune(err.Error(), '\n') {
				t.Errorf("the refusal holds a line break: %q", err.Error())
			}
			if joined != tc.join {
				t.Fatalf("join %+v, want %+v", joined, tc.join)
			}
		})
	}
}

// A refusal quotes a record's ref and commit as Go string literals of at
// most QuoteLimit bytes each, cut at a rune's start: a record of any size
// gives a short message that writes no line.
func TestARecordsValuesAreQuotedShort(t *testing.T) {
	if got := Quoted(strings.Repeat("a", QuoteLimit)); got != `"`+strings.Repeat("a", QuoteLimit)+`"` {
		t.Errorf("a value of the bound is cut: %s", got)
	}
	if got := Quoted(strings.Repeat("a", QuoteLimit+1)); got != `"`+strings.Repeat("a", QuoteLimit)+`"…` {
		t.Errorf("a value over the bound is not cut at it: %s", got)
	}
	// A two-byte rune across the bound is left out whole.
	if got := Quoted(strings.Repeat("a", QuoteLimit-1) + "é"); got != `"`+strings.Repeat("a", QuoteLimit-1)+`"…` {
		t.Errorf("a rune across the bound is cut in two: %s", got)
	}
	untagged := "c000000000000000000000000000000000000000"
	tpl := Template{ID: "kit", Source: kit, Versions: []Version{{Version: "1.0.0", Tag: "1.0.0", Commit: "a000000000000000000000000000000000000000"}}}
	for name, rec := range map[string]Record{
		"a long commit": {Source: kit, Ref: "1.0.0", Commit: strings.Repeat("\x1b\n", 1<<19)},
		"a long ref":    {Source: kit, Ref: strings.Repeat("\x1b\n", 1<<19), Commit: untagged},
	} {
		_, err := VersionOf(rec, tpl)
		if err == nil {
			t.Fatalf("%s: the rule gave a version", name)
		}
		if n := len(err.Error()); n > 4*QuoteLimit+300 || !strings.Contains(err.Error(), "…") || strings.ContainsRune(err.Error(), '\n') {
			t.Errorf("%s: the refusal is %d bytes, not cut short: %.200q", name, n, err.Error())
		}
	}
}
