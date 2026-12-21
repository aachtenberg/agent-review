package main

import (
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
)

type ghRepo struct{ name, visibility string }

// ownerRepos lists owner's own repos (not forks, not archived), by name.
func ownerRepos() ([]ghRepo, error) {
	out, err := gh("repo", "list", owner, "-L", "500", "--no-archived", "--source",
		"--json", "name,visibility", "--jq", `.[] | .name + " " + .visibility`)
	if err != nil {
		return nil, err
	}
	var repos []ghRepo
	for _, l := range strings.Split(out, "\n") {
		if f := strings.Fields(l); len(f) == 2 {
			repos = append(repos, ghRepo{f[0], f[1]})
		}
	}
	sort.Slice(repos, func(i, j int) bool { return repos[i].name < repos[j].name })
	return repos, nil
}

// A caller is a repo's agent-review.yml, read from its default branch.
type caller struct {
	repo ghRepo
	wf   string // "" when the repo has none
	err  error  // reading it failed for another reason than its absence
}

// readCallers reads every repo's workflow, a few at a time. It reads each
// repo directly, because GitHub's code search misses some.
func readCallers(repos []ghRepo) []caller {
	out := make([]caller, len(repos))
	parallel(len(repos), func(i int) {
		r := repos[i]
		f, err := ghFile(owner+"/"+r.name, wf, "")
		if err != nil && strings.Contains(err.Error(), "HTTP 404") {
			err = nil
		}
		out[i] = caller{repo: r, wf: f, err: err}
	})
	return out
}

var (
	usesRef   = regexp.MustCompile(`agent-review/\.github/workflows/review\.yml@(\S*)`)
	runnerKey = regexp.MustCompile(`(?m)^ *runner: *(.*)$`)
)

// list-repos: every repo that has the reviewer, with the ref and runner its
// workflow uses.
func listRepos(args []string) {
	if len(args) > 0 {
		die("list-repos takes no arguments")
	}
	repos, err := ownerRepos()
	if err != nil {
		die("Couldn't list %s's repos (%v). Check: gh auth status", owner, err)
	}
	fmt.Printf("%-28s %-8s %-6s %s\n", "REPO", "VISIBLE", "REF", "RUNNER")
	for _, c := range readCallers(repos) {
		if c.err != nil {
			fmt.Fprintf(os.Stderr, "%-28s couldn't read its workflow: %v\n", c.repo.name, c.err)
			continue
		}
		if c.wf == "" {
			continue
		}
		ref, runner := "local", "ubuntu-latest"
		if m := usesRef.FindStringSubmatch(c.wf); m != nil {
			ref = m[1]
		}
		if m := runnerKey.FindStringSubmatch(c.wf); m != nil && m[1] != "" {
			runner = m[1]
		}
		fmt.Printf("%-28s %-8s %-6s %s\n", c.repo.name, c.repo.visibility, ref, runner)
	}
}
