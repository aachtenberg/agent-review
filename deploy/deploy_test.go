package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The example's top-level permissions block, as it is today.
const exampleTop = "permissions:\n  contents: read\n  pull-requests: write\n  issues: write\n" +
	"  # For the agent-review status on the PR's head commit. Without it GitHub\n" +
	"  # won't start the reviewer, which asks for it.\n  statuses: write\n"

const usesLine = "    uses: aachtenberg/agent-review/.github/workflows/review.yml@v1\n"

func TestPerms(t *testing.T) {
	review := read(t, "../.github/workflows/review.yml")
	example := read(t, "../examples/agent-review.yml")
	if !strings.Contains(example, exampleTop) || !strings.Contains(example, usesLine) {
		t.Fatal("examples/agent-review.yml changed; update these tests")
	}
	cases := []struct {
		name, caller, want string // want: the missing grants, or "error: ..."
	}{
		{"the example", example, ""},
		{"top-level, one missing", strings.Replace(example, "  statuses: write\n", "", 1), "statuses: write"},
		{"top-level, too low", strings.Replace(example, "statuses: write", "statuses: read", 1), "statuses: write"},
		{"read-all", strings.Replace(example, exampleTop, "permissions: read-all\n", 1), "pull-requests: write issues: write statuses: write"},
		{"write-all", strings.Replace(example, exampleTop, "permissions: write-all # all\n", 1), ""},
		{"{}", strings.Replace(example, exampleTop, "permissions: {}\n", 1), "contents: read pull-requests: write issues: write statuses: write"},
		{"unreadable shorthand", strings.Replace(example, exampleTop, "permissions: read-some\n", 1), "error: a permissions: value this can't read"},
		// The job's own block replaces the top-level one for that job.
		{"job-level", strings.Replace(example, usesLine,
			"    permissions:\n      contents: read\n      # a comment\n      issues: write\n"+usesLine, 1),
			"pull-requests: write statuses: write"},
		// Another job's block doesn't count.
		{"other job's block", strings.Replace(strings.Replace(example, exampleTop, "", 1), "jobs:\n",
			"jobs:\n  other:\n    permissions:\n      contents: write\n    runs-on: x\n", 1), "error: no permissions: block"},
		{"no uses", strings.Replace(example, "review.yml@v1", "other.yml@v1", 1), "error: no job that uses: review.yml"},
		{"no block", strings.Replace(example, exampleTop, "", 1), "error: no permissions: block"},
	}
	for _, c := range cases {
		missing, err := missingPerms(review, c.caller)
		got := ""
		if err != nil {
			got = "error: " + err.Error()
		} else {
			var s []string
			for _, m := range missing {
				s = append(s, m.String())
			}
			got = strings.Join(s, " ")
		}
		if got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestFixPerms(t *testing.T) {
	review := read(t, "../.github/workflows/review.yml")
	example := read(t, "../examples/agent-review.yml")

	// A missing grant goes after the block's last one, at its indent; the
	// rest of the file is kept as it was.
	fixed, err := fixPerms(review, strings.Replace(example, "  statuses: write\n", "", 1))
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(example, "  # won't start the reviewer, which asks for it.\n  statuses: write\n",
		"  # won't start the reviewer, which asks for it.\n", 1)
	want = strings.Replace(want, "  issues: write\n", "  issues: write\n  statuses: write\n", 1)
	if fixed != want {
		t.Errorf("added grant:\n%s", fixed)
	}

	// A grant at a lower level is raised in place.
	if fixed, _ := fixPerms(review, strings.Replace(example, "statuses: write", "statuses: read", 1)); fixed != example {
		t.Errorf("raised grant:\n%s", fixed)
	}

	// Nothing missing: unchanged.
	if fixed, _ := fixPerms(review, example); fixed != example {
		t.Error("changed a caller that grants everything")
	}

	// A shorthand can't be added to.
	if _, err := fixPerms(review, strings.Replace(example, exampleTop, "permissions: read-all\n", 1)); err == nil ||
		!strings.Contains(err.Error(), "shorthand") {
		t.Errorf("shorthand: got %v", err)
	}

	// With every grant gone from the job's block, the fix fills that block,
	// not the top-level one.
	job := strings.Replace(example, usesLine, "    permissions:\n      contents: read\n"+usesLine, 1)
	fixed, err = fixPerms(review, job)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fixed, "    permissions:\n      contents: read\n      pull-requests: write\n      issues: write\n      statuses: write\n"+usesLine) {
		t.Errorf("job-level fix:\n%s", fixed)
	}
	if m, _ := missingPerms(review, fixed); len(m) != 0 {
		t.Errorf("still missing after the fix: %v", m)
	}
}

func policy(t *testing.T, js string) actionsPolicy {
	t.Helper()
	var p actionsPolicy
	if err := json.Unmarshal([]byte(js), &p); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPolicyVerdict(t *testing.T) {
	events := func(name, enforcement, conditions, allowed string) string {
		return `{"name":"` + name + `","enforcement":"` + enforcement + `",` + conditions +
			`"rules":[{"type":"restrict_action_events","parameters":{"allowed_events":` + allowed + `}}]}`
	}
	only := func(paths string) string {
		return `"conditions":{"workflow_path":{"include":` + paths + `,"exclude":[]}},`
	}
	both := `["issue_comment","pull_request_target"]`
	cases := []struct {
		name      string
		policies  []string
		allowedBy string
		blocking  string
	}{
		{"none", nil, "", ""},
		{"ours", []string{events("A", "active", only(`["`+wf+`"]`), both)}, "A", ""},
		{"every workflow", []string{events("A", "active", only(`["~ALL"]`), both)}, "A", ""},
		{"no conditions", []string{events("A", "active", "", both)}, "A", ""},
		{"empty include", []string{events("A", "active", only(`[]`), both)}, "A", ""},
		{"glob", []string{events("A", "active", only(`[".github/workflows/*.yml"]`), both)}, "A", ""},
		{"disabled", []string{events("A", "disabled", "", both)}, "", ""},
		{"other workflow", []string{events("A", "active", only(`[".github/workflows/ci.yml"]`), `["push"]`)}, "", ""},
		{"excluded", []string{events("A", "active",
			`"conditions":{"workflow_path":{"include":["~ALL"],"exclude":["`+wf+`"]}},`, `["push"]`)}, "", ""},
		{"actors only", []string{`{"name":"A","enforcement":"active","rules":[{"type":"restrict_actions_actors","parameters":{}}]}`}, "", ""},
		{"no issue_comment", []string{events("B", "active", "", `["pull_request_target","push"]`)},
			"", `"B" doesn't allow: issue_comment`},
		{"neither", []string{events("C", "active", "", `["push"]`)},
			"", `"C" doesn't allow: pull_request_target issue_comment`},
		// One that allows both doesn't outweigh one that blocks.
		{"allows and blocks", []string{events("A", "active", "", both), events("B", "active", "", `["pull_request_target"]`)},
			"A", `"B" doesn't allow: issue_comment`},
	}
	for _, c := range cases {
		var pols []actionsPolicy
		for _, js := range c.policies {
			pols = append(pols, policy(t, js))
		}
		allowedBy, blocking := policyVerdict(pols, wf)
		if allowedBy != c.allowedBy || strings.Join(blocking, "; ") != c.blocking {
			t.Errorf("%s: got (%q, %q), want (%q, %q)", c.name, allowedBy, blocking, c.allowedBy, c.blocking)
		}
	}

	// The policy add-repo adds passes its own check.
	if allowedBy, blocking := policyVerdict([]actionsPolicy{policy(t, newCallerPolicy())}, wf); allowedBy == "" || len(blocking) > 0 {
		t.Errorf("our policy: got (%q, %q)", allowedBy, blocking)
	}
}

func TestPrivateWorkflow(t *testing.T) {
	example := read(t, "../examples/agent-review.yml")
	got, err := privateWorkflow(example, "http://ollama.lan:11434/v1")
	if err != nil {
		t.Fatal(err)
	}
	want := "    # Private repo: our self-hosted runner, with the local Ollama as fallback.\n" +
		"    with:\n      runner: ubuntu-itx-01\n      fallback_model: ollama/gemma4:26b\n" +
		"      ollama_base_url: http://ollama.lan:11434/v1\n    secrets:\n"
	if !strings.Contains(got, want) {
		t.Errorf("no private with: block:\n%s", got)
	}
	if strings.Contains(got, "runner: ubuntu-latest") || strings.Contains(got, "# Public repo") {
		t.Errorf("the public block is still there:\n%s", got)
	}
	if strings.Count(got, "    with:\n") != 1 {
		t.Errorf("want one with: block:\n%s", got)
	}
	if _, err := privateWorkflow("name: x\n", "u"); err == nil {
		t.Error("no error for an example without the blocks")
	}
}

func TestShellQuote(t *testing.T) {
	for _, s := range []string{"", "plain", "it's", `a "b" $c \d`, "line\nbreak", "''"} {
		out, err := exec.Command("sh", "-c", "printf %s "+shellQuote(s)).Output()
		if err != nil || string(out) != s {
			t.Errorf("%q: got %q (%v)", s, out, err)
		}
	}
}

func TestRunnerSetup(t *testing.T) {
	// The embedded script is valid bash.
	if out, err := exec.Command("bash", "-n", "-c", runnerSetup).CombinedOutput(); err != nil {
		t.Fatalf("runner-setup.sh: %v\n%s", err, out)
	}
	// It runs no commands where it only means to print them.
	if strings.Contains(strings.Join(strings.Split(runnerSetup, "\n")[6:], "\n"), "`") {
		t.Error("a backtick in runner-setup.sh's code would run a command")
	}
	// The script and its arguments reach bash intact through ssh's shell.
	args := []string{"repo", "owner/repo", "tok'en", "host name", "label", "1.2.3"}
	out, err := exec.Command("sh", "-c", remoteBash(`printf '%s|' "$@"`, args...)).Output()
	if want := strings.Join(args, "|") + "|"; err != nil || string(out) != want {
		t.Errorf("got %q (%v), want %q", out, err, want)
	}
}
