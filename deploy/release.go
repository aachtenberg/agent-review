package main

// release: roll out agent-review's main to every repo, or go back.
//
// Every repo uses agent-review at the v1 tag, so a release just moves v1.
// Before moving it, this shows what's changing, checks that the review image
// runs on the runner host (its CPU has no AVX2) and that every repo's
// workflow grants the permissions the new version asks for, then asks you to
// confirm. Every repo picks up the change on its next review.

import (
	"fmt"
	"os"
	"regexp"
	"strings"
)

var agentImage = regexp.MustCompile(`(?m)^ *AGENT_IMAGE: *(.*)$`)

func release(args []string) {
	dry, target := false, "origin/main"
	for _, a := range args {
		switch {
		case a == "--dry-run":
			dry = true
		case strings.HasPrefix(a, "-"):
			die("unknown option %s", a)
		default:
			target = a
		}
	}
	if err := os.Chdir(repoRoot()); err != nil {
		die("%v", err)
	}

	if _, err := git("fetch", "-q", "--tags", "--force", "origin"); err != nil {
		die("Couldn't fetch from origin: %v", err)
	}
	newC, err := git("rev-parse", "--verify", "-q", target+"^{commit}")
	if err != nil {
		die("%s isn't a commit here.", target)
	}
	oldC, err := git("rev-parse", "v1^{commit}")
	if err != nil {
		die("There's no v1 tag here: %v", err)
	}
	if _, err := git("merge-base", "--is-ancestor", newC, "origin/main"); err != nil {
		die("%s isn't on main. Merge it first.", target)
	}
	if newC == oldC {
		fmt.Printf("v1 is already at %s. Nothing to do.\n", newC[:7])
		return
	}

	fmt.Printf("v1 is at %s. Moving it to %s.\n", oldC[:7], newC[:7])
	var log string
	if _, err := git("merge-base", "--is-ancestor", oldC, newC); err == nil {
		fmt.Println("Going out:")
		log, _ = git("log", "--first-parent", "--format=  %h %s", oldC+".."+newC)
	} else {
		fmt.Println("This goes BACK to an older version. Taken out:")
		log, _ = git("log", "--first-parent", "--format=  %h %s", newC+".."+oldC)
	}
	fmt.Println(log)

	review, err := git("show", newC+":.github/workflows/review.yml")
	if err != nil {
		die("Couldn't read review.yml at %s: %v", newC[:7], err)
	}
	review += "\n"
	img := ""
	if m := agentImage.FindStringSubmatch(review); m != nil {
		img = strings.TrimSpace(m[1])
	}
	if strings.HasPrefix(img, "ghcr.io/"+owner+"/agent-review@sha256:") {
		fmt.Printf("\nChecking the review image runs on %s...\n", runnerHost)
		q := shellQuote(img)
		if err := attached("ssh", "-n", "-o", "BatchMode=yes", "-o", "ConnectTimeout=10", runnerHost,
			"docker pull -q "+q+" >/dev/null && docker run --rm "+q+" opencode --version"); err != nil {
			die("The image didn't run on %s, so the private repos' reviews would fail. Nothing was changed.", runnerHost)
		}
		fmt.Println("  ✓ it runs")
	} else {
		fmt.Println("(This version doesn't use the prebuilt image, so there's no image to check.)")
	}

	// GitHub won't start the reviewer for a repo whose workflow grants less
	// than the reviewer's job asks for, so a release that asks for more would
	// stop those repos' reviews. add-repo opens the PR that fixes a repo.
	fmt.Println("\nChecking each repo's workflow grants what this version asks for...")
	repos, err := ownerRepos()
	if err != nil {
		die("Couldn't list %s's repos (%v). Check: gh auth status. Nothing was changed.", owner, err)
	}
	var short []string
	checked := 0
	for _, c := range readCallers(repos) {
		if c.err != nil {
			die("Couldn't read %s's workflow: %v. Run this again. Nothing was changed.", c.repo.name, c.err)
		}
		if !strings.Contains(c.wf, "agent-review/.github/workflows/review.yml@v1") {
			continue
		}
		checked++
		missing, err := missingPerms(review, c.wf)
		switch {
		case err != nil:
			short = append(short, fmt.Sprintf("    %s: %v", c.repo.name, err))
		case len(missing) > 0:
			var s []string
			for _, m := range missing {
				s = append(s, m.String())
			}
			short = append(short, fmt.Sprintf("    %s: %s", c.repo.name, strings.Join(s, " ")))
		}
	}
	if checked == 0 {
		die("Found no repo that uses v1, which can't be right. Nothing was changed.")
	}
	if len(short) > 0 {
		die("These repos' workflows don't grant everything this version asks for, so their reviews would stop:\n%s\n"+
			"  For each one, run `go run ./deploy add-repo <repo>` and merge the PR it opens. Then release. Nothing was changed.",
			strings.Join(short, "\n"))
	}
	fmt.Printf("  ✓ all %d repos on v1 do\n", checked)

	if dry {
		fmt.Println("\nDry run: v1 not moved.")
		return
	}
	fmt.Println()
	if yn := ask(fmt.Sprintf("Move v1 to %s? Every repo's next review uses it. [y/N] ", newC[:7])); yn != "y" && yn != "Y" {
		die("Not moved.")
	}
	if _, err := git("tag", "-f", "v1", newC); err != nil {
		die("Couldn't move the tag here: %v", err)
	}
	if _, err := git("push", "-q", "-f", "origin", "refs/tags/v1"); err != nil {
		die("Couldn't push v1: %v\n  The local tag moved; run this again to push it.", err)
	}
	fmt.Printf("✓ v1 is at %s.\n\nTo undo:  go run ./deploy release %s\n", newC[:7], oldC[:7])
}
