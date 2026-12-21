package main

// Does a repo's workflow grant every permission review.yml's job asks for?
//
// GitHub won't start a reusable workflow whose job asks for a permission its
// caller doesn't grant, so such a repo gets no reviews at all. Moving v1 to a
// review.yml that asks for a new permission would do that to every repo whose
// workflow hasn't been updated yet. release checks each repo with this first,
// and add-repo uses fixPerms to open a PR that adds what's missing.
//
// It reads the job's `permissions:` in review.yml, and the caller's: the
// block of the job that `uses:` review.yml when it has one (GitHub then
// ignores the top-level one for that job), else the top-level one. A block
// is `name: level` lines or a shorthand (read-all, write-all, {}). Simple
// YAML only, as in examples/agent-review.yml: jobs at the usual two-space
// indent. It reads lines, not YAML, so that a fix changes only the lines it
// adds and keeps the caller's comments and layout.

import (
	"fmt"
	"os"
	"regexp"
	"strings"
)

var permRank = map[string]int{"none": 0, "read": 1, "write": 2}
var permShorthand = map[string]string{"read-all": "read", "write-all": "write", "{}": "none"}

// A grant is one `name: level` line of a permissions block.
type grant struct {
	name, level string
	line        int // index into the lines
}

func (g grant) String() string { return g.name + ": " + g.level }

// A permBlock is a `permissions:` key and what it grants.
type permBlock struct {
	// every is the level a shorthand gives every name: "" for a mapping,
	// "?" for a value this can't read.
	every  string
	grants []grant
	end    int    // index just past the last grant
	pad    string // the grants' indent
}

func (b permBlock) level(name string) string {
	if b.every != "" {
		return b.every
	}
	for _, g := range b.grants {
		if g.name == name {
			return g.level
		}
	}
	return "none"
}

var grantLine = regexp.MustCompile(`^( +)([a-z-]+):[ \t]*(none|read|write)[ \t]*(#.*)?$`)

// findPerms returns the `permissions:` key at this indent in lines[lo:hi],
// or nil.
func findPerms(lines []string, indent, lo, hi int) *permBlock {
	head := regexp.MustCompile(`^` + strings.Repeat(" ", indent) + `permissions:[ \t]*([^\s#]*)[ \t]*(#.*)?$`)
	start := -1
	for i := lo; i < hi; i++ {
		if head.MatchString(lines[i]) {
			start = i
			break
		}
	}
	if start < 0 {
		return nil
	}
	if value := head.FindStringSubmatch(lines[start])[1]; value != "" {
		every, known := permShorthand[value]
		if !known {
			every = "?"
		}
		return &permBlock{every: every}
	}
	b := &permBlock{end: start + 1}
	for i := start + 1; i < hi; i++ {
		l := lines[i]
		if strings.TrimSpace(l) == "" || strings.HasPrefix(strings.TrimLeft(l, " \t"), "#") {
			continue
		}
		m := grantLine.FindStringSubmatch(l)
		// Grants are siblings, all at one indent deeper than the key.
		if m == nil || len(m[1]) <= indent || (b.pad != "" && m[1] != b.pad) {
			break
		}
		b.pad = m[1]
		b.grants = append(b.grants, grant{m[2], m[3], i})
		b.end = i + 1
	}
	if b.pad == "" {
		b.pad = strings.Repeat(" ", indent+2)
	}
	return b
}

// A permsError means the caller can't be checked, or can't be fixed.
type permsError struct{ why string }

func (e permsError) Error() string { return e.why }

var (
	usesReview = regexp.MustCompile(`^    uses:\s*\S*\.github/workflows/review\.yml(@\S*)?\s*(#.*)?$`)
	topOrJob   = regexp.MustCompile(`^(  )?([A-Za-z0-9_-]+|"[^"]*"|'[^']*'):`)
)

// neededPerms is what review.yml's job asks for, in its order.
func neededPerms(review string) ([]grant, error) {
	lines := strings.Split(review, "\n")
	job := findPerms(lines, 4, 0, len(lines))
	if job == nil || job.every != "" {
		return nil, fmt.Errorf("review.yml: the job has no permissions block of name: level lines")
	}
	return job.grants, nil
}

// callerPerms finds the block that applies to the caller's job that uses
// review.yml.
func callerPerms(lines []string) (*permBlock, error) {
	uses := -1
	for i, l := range lines {
		if usesReview.MatchString(l) {
			uses = i
			break
		}
	}
	if uses < 0 {
		return nil, permsError{"no job that uses: review.yml"}
	}
	// The job runs from its name line (indent 2) to the next job's, or to
	// the next top-level key.
	lo, hi := 0, len(lines)
	for i, l := range lines {
		if !topOrJob.MatchString(l) {
			continue
		}
		if i < uses {
			lo = i
		} else if i > uses {
			hi = i
			break
		}
	}
	b := findPerms(lines, 4, lo, hi)
	if b == nil {
		b = findPerms(lines, 0, 0, len(lines))
	}
	if b == nil {
		return nil, permsError{"no permissions: block"}
	}
	if b.every == "?" {
		return nil, permsError{"a permissions: value this can't read"}
	}
	return b, nil
}

// missingPerms is each grant review.yml asks for that the caller lacks, at
// the level asked for.
func missingPerms(review, caller string) ([]grant, error) {
	need, err := neededPerms(review)
	if err != nil {
		return nil, err
	}
	have, err := callerPerms(strings.Split(caller, "\n"))
	if err != nil {
		return nil, err
	}
	var missing []grant
	for _, g := range need {
		if permRank[have.level(g.name)] < permRank[g.level] {
			missing = append(missing, grant{name: g.name, level: g.level})
		}
	}
	return missing, nil
}

// fixPerms returns the caller with every missing grant added to its block,
// or raised to the level asked for.
func fixPerms(review, caller string) (string, error) {
	missing, err := missingPerms(review, caller)
	if err != nil {
		return "", err
	}
	lines := strings.Split(caller, "\n")
	have, _ := callerPerms(lines)
	if len(missing) > 0 && have.every != "" {
		return "", permsError{"permissions: is a shorthand, which can't be added to; list each permission instead"}
	}
	end := have.end
	for _, m := range missing {
		line := have.pad + m.String()
		replaced := false
		for _, g := range have.grants {
			if g.name == m.name { // granted, but at a lower level
				lines[g.line] = line
				replaced = true
			}
		}
		if !replaced {
			lines = append(lines[:end], append([]string{line}, lines[end:]...)...)
			end++
		}
	}
	return strings.Join(lines, "\n"), nil
}

// perms REVIEW_YML CALLER_YML [--fix]: prints each missing grant, e.g.
// `statuses: write`, or with --fix the caller with them added. Exits 2 when
// it can't tell, or when --fix can't add to the block (a shorthand).
func permsCmd(args []string) {
	if len(args) < 2 || len(args) > 3 || (len(args) == 3 && args[2] != "--fix") {
		fmt.Fprintln(os.Stderr, "usage: go run ./deploy perms REVIEW_YML CALLER_YML [--fix]")
		os.Exit(2)
	}
	read := func(p string) string {
		b, err := os.ReadFile(p)
		if err != nil {
			die("%v", err)
		}
		return string(b)
	}
	review, caller := read(args[0]), read(args[1])
	fail := func(err error) {
		fmt.Fprintln(os.Stderr, err)
		if _, cant := err.(permsError); cant {
			os.Exit(2)
		}
		os.Exit(1)
	}
	if len(args) == 3 {
		fixed, err := fixPerms(review, caller)
		if err != nil {
			fail(err)
		}
		fmt.Print(fixed)
		return
	}
	missing, err := missingPerms(review, caller)
	if err != nil {
		fail(err)
	}
	for _, m := range missing {
		fmt.Println(m)
	}
}
