package main

// add-repo: add the agent reviewer to a repo, or check one (--dry-run).
//
// Run it on your own machine, from a clone of agent-review. It checks the
// repo and only does what's missing, so it's safe to run again.
//  1. The OpenRouter key: asks you to paste it if the repo doesn't have it.
//  2. Private repos only: a runner for the repo on the runner host, over
//     ssh. It asks for your sudo password there.
//     Public repos only: an Actions policy that lets the workflow start on
//     pull_request_target, which GitHub blocks in public repos by default.
//  3. The workflow: opens a PR that adds it. You merge the PR. If it's there
//     but doesn't grant a permission the reviewer on main asks for, the PR
//     adds that instead.

import (
	_ "embed"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	addBranch    = "add-agent-review"
	updateBranch = "agent-review-permissions"
)

//go:embed runner-setup.sh
var runnerSetup string

func addRepo(args []string) {
	dry, name := false, ""
	for _, a := range args {
		switch {
		case a == "--dry-run":
			dry = true
		case strings.HasPrefix(a, "-"):
			die("unknown option %s", a)
		default:
			name = strings.TrimPrefix(a, owner+"/")
		}
	}
	if name == "" {
		die("usage: go run ./deploy add-repo <repo> [--dry-run]    e.g. go run ./deploy add-repo snow-query")
	}
	root := repoRoot()
	repo := owner + "/" + name
	if dry {
		fmt.Println("Dry run: checking only, changing nothing.")
	}

	step("Checking %s", repo)
	if _, err := exec.LookPath("gh"); err != nil {
		die("Install the GitHub CLI first: https://cli.github.com")
	}
	// gh auth status lists the login's scopes (to stderr on older versions).
	status, err := exec.Command("gh", "auth", "status").CombinedOutput()
	if err != nil {
		die("Log in first: gh auth login")
	}
	if !strings.Contains(string(status), "'workflow'") {
		die("Your gh login can't add workflow files. Run: gh auth refresh -s workflow")
	}
	info, err := gh("repo", "view", repo, "--json", "visibility,defaultBranchRef,viewerPermission",
		"--jq", `[.visibility, .defaultBranchRef.name, .viewerPermission] | @tsv`)
	if err != nil {
		die("Can't find %s. Check the name.", repo)
	}
	f := strings.Split(info, "\t")
	if len(f) != 3 {
		die("Couldn't read %s's details: %q", repo, info)
	}
	vis, base, perm := f[0], f[1], f[2]
	if perm != "ADMIN" {
		if perm == "" {
			perm = "none"
		}
		die("You need admin access to %s (you have %s). Ask the owner.", repo, perm)
	}
	ok("%s repo, default branch %s", vis, base)

	setKey(repo, dry)
	if vis != "PUBLIC" {
		setRunner(repo, name, dry)
	} else {
		setPolicy(repo, dry)
	}
	setWorkflow(root, repo, vis, base, dry)
}

// --- 1. The OpenRouter key -------------------------------------------------------

func setKey(repo string, dry bool) {
	step("OpenRouter key")
	names, err := gh("secret", "list", "-R", repo, "--json", "name", "--jq", ".[].name")
	if err != nil {
		die("Couldn't list %s's secrets: %v", repo, err)
	}
	for _, n := range strings.Fields(names) {
		if n == "OPENROUTER_API_KEY" {
			ok("already set")
			return
		}
	}
	if dry {
		todo("would ask you to paste the OpenRouter API key")
		return
	}
	// Ask here, and refuse empty: piped from somewhere else, an empty key
	// would quietly be stored.
	if !isTerminal() {
		die("This step needs you to paste the key, and nothing can be typed here.\n  Run it in a terminal window.")
	}
	key := askSecret("    Paste the OpenRouter API key and press Enter (ask the owner if you don't have it): ")
	if key == "" {
		die("No key pasted, so nothing was set. Run it again and paste the key.")
	}
	// gh secret set reads the value from stdin when it isn't a terminal.
	if _, err := run(key, "gh", "secret", "set", "OPENROUTER_API_KEY", "-R", repo); err != nil {
		die("Couldn't set the key: %v", err)
	}
	ok("set")
}

// --- 2. The runner (private repos) ------------------------------------------------

// remoteBash is the command line that runs script with args in bash on
// the other end of ssh, whose shell reads it as one string.
func remoteBash(script string, args ...string) string {
	remote := "bash -c " + shellQuote(script) + " _"
	for _, a := range args {
		remote += " " + shellQuote(a)
	}
	return remote
}

func canSSH() bool {
	return exec.Command("ssh", "-n", "-o", "BatchMode=yes", "-o", "ConnectTimeout=10", runnerHost, "true").Run() == nil
}

func setRunner(repo, name string, dry bool) {
	step("Runner on %s", runnerHost)
	runners := func() string {
		out, err := gh("api", "repos/"+repo+"/actions/runners",
			"--jq", `.runners[] | .status + " " + ([.labels[].name] | join(","))`)
		if err != nil {
			die("Couldn't list %s's runners: %v", repo, err)
		}
		return out
	}
	online := regexp.MustCompile(`(?m)^online .*\b` + regexp.QuoteMeta(runnerLabel) + `\b`)
	have := runners()
	switch {
	case online.MatchString(have):
		ok("online, with the %s label", runnerLabel)
		return
	case have != "":
		die("%s has a runner, but it's offline or missing the %s label:\n    %s\n  To start it, on %s run:\n    sudo systemctl start actions.runner.%s-%s.%s",
			repo, runnerLabel, strings.ReplaceAll(have, "\n", "\n    "), runnerHost, owner, name, runnerHost)
	case dry:
		if canSSH() {
			ok("can ssh to %s", runnerHost)
		} else {
			todo("can't ssh to %s yet; ask the owner for access", runnerHost)
		}
		todo("would install a runner in ~/actions-runner-%s on %s", name, runnerHost)
		return
	}
	if !canSSH() {
		die("Can't ssh to %s. Ask the owner for access, then run this again.", runnerHost)
	}
	token, err := gh("api", "-X", "POST", "repos/"+repo+"/actions/runners/registration-token", "--jq", ".token")
	if err != nil {
		die("Couldn't get a runner registration token: %v", err)
	}
	fmt.Printf("    Installing. It will ask for your sudo password on %s.\n", runnerHost)
	// Its own failures say what to do; the wait below reports the outcome.
	_ = attached("ssh", "-t", runnerHost,
		remoteBash(runnerSetup, name, repo, token, runnerHost, runnerLabel, runnerVersion))
	isOnline := func() bool {
		out, _ := gh("api", "repos/"+repo+"/actions/runners", "--jq", ".runners[].status")
		for _, s := range strings.Fields(out) {
			if s == "online" {
				return true
			}
		}
		return false
	}
	for i := 0; i < 12 && !isOnline(); i++ {
		time.Sleep(5 * time.Second)
	}
	if !isOnline() {
		die("The runner was installed but isn't online. On %s run:\n    sudo systemctl status actions.runner.%s-%s.%s",
			runnerHost, owner, name, runnerHost)
	}
	ok("installed and online")
}

// --- 2. The Actions policy (public repos) ------------------------------------------
// policy.go says why.

func setPolicy(repo string, dry bool) {
	step("Actions policy for pull_request_target")
	policies, err := repoPolicies(repo)
	if err != nil {
		die("Couldn't read %s's Actions policies: %v", repo, err)
	}
	allowedBy, blocking := policyVerdict(policies, wf)
	switch {
	case len(blocking) > 0:
		die("%s has an Actions policy for %s that blocks events the reviewer needs:\n    %s\n  Add them to it at https://github.com/%s/settings/actions/policies, then run this again.",
			repo, wf, strings.Join(blocking, "\n    "), repo)
	case allowedBy != "":
		ok("allowed by the policy %q", allowedBy)
	case dry:
		todo("would add a policy allowing %s for %s", strings.Join(callerEvents, " and "), wf)
	default:
		if _, err := run(newCallerPolicy(), "gh", "api", "-X", "POST", "-H", "X-GitHub-Api-Version: "+policyAPIVersion,
			"repos/"+repo+"/actions/policies", "--input", "-"); err != nil {
			die("Couldn't add the policy: %v\n  Add it by hand: README.md's Quick start says how.", err)
		}
		ok("added")
	}
}

// --- 3. The workflow ----------------------------------------------------------------

// openPR opens a PR in repo, from a new branch off base, that writes content
// to the workflow. blob is the sha of the workflow it replaces; without it,
// the PR can only add the workflow, and GitHub refuses it if it's already
// there. Returns the PR's URL.
func openPR(repo, base, branch, content, title, body, blob string) string {
	if _, err := gh("api", "repos/"+repo+"/branches/"+branch); err == nil {
		die("%s already has a branch named %s. Merge or close its PR, delete the branch, and run this again.", repo, branch)
	}
	sha, err := gh("api", "repos/"+repo+"/git/ref/heads/"+base, "--jq", ".object.sha")
	if err != nil {
		die("Couldn't read %s's %s branch: %v", repo, base, err)
	}
	if _, err := gh("api", "-X", "POST", "repos/"+repo+"/git/refs", "-f", "ref=refs/heads/"+branch, "-f", "sha="+sha); err != nil {
		die("Couldn't create the branch %s: %v", branch, err)
	}
	put := []string{"api", "-X", "PUT", "repos/" + repo + "/contents/" + wf, "-f", "branch=" + branch,
		"-f", "message=" + title + " (" + owner + "/agent-review)",
		"-f", "content=" + base64.StdEncoding.EncodeToString([]byte(content))}
	if blob != "" {
		put = append(put, "-f", "sha="+blob)
	}
	if _, err := gh(put...); err != nil {
		die("Couldn't write %s on the branch %s: %v", wf, branch, err)
	}
	url, err := gh("pr", "create", "-R", repo, "--base", base, "--head", branch, "--title", title, "--body", body)
	if err != nil {
		die("Couldn't open the PR from %s: %v", branch, err)
	}
	return strings.TrimSpace(url)
}

func setWorkflow(root, repo, vis, base string, dry bool) {
	step("Workflow")
	review := readFile(filepath.Join(root, ".github/workflows/review.yml"))
	cur, err := ghFile(repo, wf, base)
	if err != nil && !strings.Contains(err.Error(), "HTTP 404") {
		die("Couldn't read %s's %s: %v", repo, wf, err)
	}
	if err == nil {
		// Already there. It must grant everything the reviewer on main asks
		// for, or GitHub won't start the reviewer once main is released to v1.
		missing, err := missingPerms(review, cur)
		if err != nil {
			die("Can't check the permissions in %s's %s (%v). Make them match examples/agent-review.yml by hand.", repo, wf, err)
		}
		if len(missing) == 0 {
			ok("already on %s, with the permissions it needs", base)
			step("Done")
			fmt.Printf("    %s is set up. Every new PR gets a review; comment /review on a PR to run one by hand.\n", repo)
			return
		}
		var names []string
		for _, m := range missing {
			names = append(names, m.String())
		}
		todo("it's on %s, but doesn't grant: %s", base, strings.Join(names, " "))
		if dry {
			todo("would open a PR in %s that adds that to %s", repo, wf)
			step("Dry run done. Nothing was changed.")
			return
		}
		fixed, err := fixPerms(review, cur)
		if err != nil {
			die("Can't add that to %s's %s (%v). Add it by hand, as in examples/agent-review.yml.", repo, wf, err)
		}
		blob, err := gh("api", "repos/"+repo+"/contents/"+wf+"?ref="+base, "--jq", ".sha")
		if err != nil {
			die("Couldn't read %s's %s: %v", repo, wf, err)
		}
		pr := openPR(repo, base, updateBranch, fixed, "Update the agent reviewer's permissions",
			fmt.Sprintf("Adds `%s` to `%s`. The next version of [agent-review](https://github.com/%s/agent-review) asks for it. "+
				"GitHub won't run the reviewer for a workflow that grants less than it asks for, so merge this before that version is released.",
				strings.Join(names, " "), wf, owner),
			blob)
		ok("opened %s", pr)
		step("Done. One step left: merge the PR.")
		fmt.Printf("    %s\n", pr)
		return
	}

	example := readFile(filepath.Join(root, "examples/agent-review.yml"))
	content := example
	if vis != "PUBLIC" {
		// The Ollama address isn't in this public repo; take it from homelab-infra.
		url := ""
		if f, err := ghFile(owner+"/homelab-infra", wf, ""); err == nil {
			if m := regexp.MustCompile(`(?m)^ *ollama_base_url: *(.*)$`).FindStringSubmatch(f); m != nil {
				url = strings.TrimSpace(m[1])
			}
		}
		if url == "" {
			url = strings.TrimSpace(ask("    Ollama URL (like http://host:11434/v1): "))
		}
		if url == "" {
			die("No Ollama URL, so the fallback model wouldn't work. Ask the owner for it, then run this again.")
		}
		if content, err = privateWorkflow(example, url); err != nil {
			die("%v", err)
		}
	}

	if dry {
		todo("would open a PR in %s that adds %s:", repo, wf)
		show := false
		for _, l := range strings.Split(strings.TrimRight(content, "\n"), "\n") {
			show = show || regexp.MustCompile(`^ *uses:`).MatchString(l)
			if show {
				fmt.Println("        " + l)
			}
		}
		step("Dry run done. Nothing was changed.")
		return
	}

	pr := openPR(repo, base, addBranch, content, "Add the agent reviewer",
		fmt.Sprintf("Adds `%s` from [agent-review](https://github.com/%s/agent-review). After this merges, every new PR gets a review comment. "+
			"This PR can't review itself, because GitHub runs the workflow from `%s`.", wf, owner, base), "")
	ok("opened %s", pr)
	step("Done. One step left: merge the PR.")
	fmt.Printf("    %s\n    After that, every new PR in %s gets a review. Comment /review on a PR to run one by hand.\n", pr, repo)
}

var (
	publicWith  = regexp.MustCompile(`(?m)^    # Public repo:.*\n    with:\n      runner: ubuntu-latest\n`)
	privateWith = regexp.MustCompile(`(?m)^    # Private repo:.*\n((?:    #.*\n)+)`)
	uncomment   = regexp.MustCompile(`(?m)^    # ?`)
)

// privateWorkflow turns the example workflow into a private repo's: it keeps
// the example's private `with:` block, uncommented, drops the public one, and
// fills in the Ollama address.
func privateWorkflow(example, ollamaURL string) (string, error) {
	pub := publicWith.FindString(example)
	priv := privateWith.FindStringSubmatch(example)
	if pub == "" || priv == nil {
		return "", fmt.Errorf("examples/agent-review.yml no longer has the blocks add-repo expects")
	}
	block := uncomment.ReplaceAllString(priv[1], "    ")
	t := strings.ReplaceAll(example, pub, "")
	t = strings.ReplaceAll(t, priv[1], block)
	return strings.ReplaceAll(t, "http://<ollama-host>:11434/v1", ollamaURL), nil
}

func readFile(p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		die("%v", err)
	}
	return string(b)
}
