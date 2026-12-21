// The deploy tools for agent-review: add the reviewer to a repo, release a
// new version to every repo, list the repos that have it, and check a
// repo's workflow grants what the reviewer asks for.
//
// Run from a clone of agent-review:
//
//	go run ./deploy add-repo <repo> [--dry-run]
//	go run ./deploy release [<commit>] [--dry-run]
//	go run ./deploy list-repos
//	go run ./deploy perms REVIEW_YML CALLER_YML [--fix]
//
// It talks to GitHub through the gh CLI (so gh's login is the only login),
// and to the runner host over ssh. DEPLOY.md is the step-by-step guide.
package main

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
)

const (
	owner      = "aachtenberg"
	runnerHost = "ubuntu-itx-01"
	// The label private repos' workflows ask for in `runner:`.
	runnerLabel = "ubuntu-itx-01"
	// Used only if the host has no runner download to copy.
	runnerVersion = "2.338.2"
	// The caller workflow, in each repo.
	wf = ".github/workflows/agent-review.yml"
	// The REST API version the Actions policies endpoints need.
	policyAPIVersion = "2026-03-10"
)

const usage = `usage: go run ./deploy <command> [args]

  add-repo <repo> [--dry-run]    add the reviewer to a repo, or check it (--dry-run)
  release [<commit>] [--dry-run] move v1 to main (or back to <commit>) for every repo
  list-repos                     list every repo that has the reviewer
  perms REVIEW_YML CALLER_YML [--fix]
                                 print the grants CALLER_YML lacks (--fix: the caller with them added)

Run it from a clone of agent-review. DEPLOY.md says more.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	switch cmd {
	case "add-repo":
		addRepo(args)
	case "release":
		release(args)
	case "list-repos", "list":
		listRepos(args)
	case "perms":
		permsCmd(args)
	case "-h", "--help", "help":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", cmd, usage)
		os.Exit(2)
	}
}

// --- Output ------------------------------------------------------------------

func step(format string, a ...any) { fmt.Printf("\n==> %s\n", fmt.Sprintf(format, a...)) }
func ok(format string, a ...any)   { fmt.Printf("    ✓ %s\n", fmt.Sprintf(format, a...)) }
func todo(format string, a ...any) { fmt.Printf("    • %s\n", fmt.Sprintf(format, a...)) }

func die(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "\n✗ %s\n", fmt.Sprintf(format, a...))
	os.Exit(1)
}

// --- Running commands ----------------------------------------------------------

// run runs name with args, stdin from the given string, and returns its
// stdout as is. On failure the error carries the command's stderr.
func run(stdin, name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = err.Error()
		}
		return out.String(), fmt.Errorf("%s", msg)
	}
	return out.String(), nil
}

// gh runs gh and returns its stdout without the trailing newline.
func gh(args ...string) (string, error) {
	out, err := run("", "gh", args...)
	return strings.TrimRight(out, "\n"), err
}

// ghFile returns a file from a repo exactly as stored, or an error that
// says "HTTP 404" when it isn't there. ref may be empty (default branch).
func ghFile(repo, path, ref string) (string, error) {
	p := "repos/" + repo + "/contents/" + path
	if ref != "" {
		p += "?ref=" + ref
	}
	out, err := run("", "gh", "api", "-H", "Accept: application/vnd.github.raw", p)
	if err != nil {
		// On an error gh still prints the response body (GitHub's JSON
		// error) to stdout: never take that for the file.
		return "", err
	}
	return out, nil
}

func git(args ...string) (string, error) {
	out, err := run("", "git", args...)
	return strings.TrimRight(out, "\n"), err
}

// attached runs a command on this terminal: the user sees its output and
// can answer it (ssh -t, sudo).
func attached(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

// shellQuote quotes s for a POSIX shell, as one word.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// parallel calls f(i) for i in [0, n) with a few at a time, and waits.
func parallel(n int, f func(i int)) {
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for i := 0; i < n; i++ {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int) {
			defer func() { <-sem; wg.Done() }()
			f(i)
		}(i)
	}
	wg.Wait()
}

// --- Asking the user -------------------------------------------------------------

var stdin = bufio.NewReader(os.Stdin)

func isTerminal() bool {
	fi, err := os.Stdin.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// ask prints prompt and returns the line typed, without its newline.
func ask(prompt string) string {
	fmt.Print(prompt)
	line, _ := stdin.ReadString('\n')
	return strings.TrimRight(line, "\r\n")
}

// askSecret is ask without echoing what's typed. The terminal's echo is
// turned back on even if the user presses Ctrl-C.
func askSecret(prompt string) string {
	stty := func(arg string) {
		c := exec.Command("stty", arg)
		c.Stdin = os.Stdin
		_ = c.Run()
	}
	stty("-echo")
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	done := make(chan struct{})
	go func() {
		select {
		case <-sig:
			stty("echo")
			fmt.Println()
			os.Exit(130)
		case <-done:
		}
	}()
	line := ask(prompt)
	close(done)
	signal.Stop(sig)
	stty("echo")
	fmt.Println()
	return line
}

// --- The agent-review clone -----------------------------------------------------

// repoRoot is the top of the agent-review clone this runs in. Commands
// read review.yml and the example workflow from it.
func repoRoot() string {
	top, err := git("rev-parse", "--show-toplevel")
	if err == nil {
		if _, err := os.Stat(filepath.Join(top, ".github/workflows/review.yml")); err == nil {
			return top
		}
	}
	die("Run this from a clone of agent-review:\n    gh repo clone %s/agent-review && cd agent-review", owner)
	return ""
}
