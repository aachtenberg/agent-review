package main

// GitHub blocks pull_request_target in public repos unless an Actions policy
// allows it: a new PR's review then fails to start ("startup failure"), and
// only /review works. The caller workflow uses two events, pull_request_target
// and issue_comment (/review); a policy's event list is an allowlist, so a
// policy that covers the workflow must allow both. One that does is enough (a
// repo may have its own), unless another blocks one of them: that one is
// reported, not worked around, since how GitHub combines policies isn't
// documented. With none, add-repo adds one that allows just those two events,
// for just this workflow.

import (
	"encoding/json"
	"path"
	"strings"
)

// The events the caller workflow is started by.
var callerEvents = []string{"pull_request_target", "issue_comment"}

// An actionsPolicy is the part of GET /repos/{owner}/{repo}/actions/policies/{id}
// this reads.
type actionsPolicy struct {
	Name        string `json:"name"`
	Enforcement string `json:"enforcement"`
	Conditions  struct {
		WorkflowPath *struct {
			Include []string `json:"include"`
			Exclude []string `json:"exclude"`
		} `json:"workflow_path"`
	} `json:"conditions"`
	Rules []struct {
		Type       string `json:"type"`
		Parameters struct {
			AllowedEvents []string `json:"allowed_events"`
		} `json:"parameters"`
	} `json:"rules"`
}

// pathMatches: an entry is a path or a glob pattern; ~ALL is every workflow.
func pathMatches(patterns []string, p string) bool {
	for _, pat := range patterns {
		if pat == "~ALL" || pat == p {
			return true
		}
		if m, err := path.Match(pat, p); err == nil && m {
			return true
		}
	}
	return false
}

// covers says whether the policy is active and applies to workflow p. With
// no workflow_path, or an empty include list, it applies to every workflow
// it doesn't exclude.
func (pol actionsPolicy) covers(p string) bool {
	if pol.Enforcement != "active" {
		return false
	}
	wp := pol.Conditions.WorkflowPath
	if wp == nil {
		return true
	}
	if len(wp.Include) > 0 && !pathMatches(wp.Include, p) {
		return false
	}
	return !pathMatches(wp.Exclude, p)
}

// eventRules returns, for each event rule of the policy that applies to
// workflow p, the caller events it doesn't allow (an empty list: it allows
// them all). No rules returned: the policy doesn't restrict events there.
func (pol actionsPolicy) eventRules(p string) [][]string {
	if !pol.covers(p) {
		return nil
	}
	var out [][]string
	for _, r := range pol.Rules {
		if r.Type != "restrict_action_events" {
			continue
		}
		missing := []string{}
		for _, e := range callerEvents {
			allowed := false
			for _, a := range r.Parameters.AllowedEvents {
				allowed = allowed || a == e
			}
			if !allowed {
				missing = append(missing, e)
			}
		}
		out = append(out, missing)
	}
	return out
}

// policyVerdict reads a repo's policies for workflow p. allowedBy names a
// policy that allows every caller event; blocking lists, one per line, each
// policy that applies to p and blocks some of them. Both empty: no policy
// allows the events, so pull_request_target stays blocked by default.
func policyVerdict(policies []actionsPolicy, p string) (allowedBy string, blocking []string) {
	for _, pol := range policies {
		for _, missing := range pol.eventRules(p) {
			if len(missing) == 0 {
				if allowedBy == "" {
					allowedBy = pol.Name
				}
			} else {
				blocking = append(blocking, `"`+pol.Name+`" doesn't allow: `+strings.Join(missing, " "))
			}
		}
	}
	return allowedBy, blocking
}

// The policy add-repo adds when a public repo has none that allows the events.
func newCallerPolicy() string {
	body := map[string]any{
		"name":        "Allow agent-review on PRs",
		"enforcement": "active",
		"conditions": map[string]any{
			"workflow_path": map[string]any{"include": []string{wf}, "exclude": []string{}},
		},
		"rules": []any{map[string]any{
			"type":       "restrict_action_events",
			"parameters": map[string]any{"allowed_events": callerEvents},
		}},
	}
	b, _ := json.Marshal(body)
	return string(b)
}

// repoPolicies fetches every Actions policy of repo.
func repoPolicies(repo string) ([]actionsPolicy, error) {
	ids, err := gh("api", "-H", "X-GitHub-Api-Version: "+policyAPIVersion,
		"repos/"+repo+"/actions/policies", "--paginate", "--jq", ".policies[].id")
	if err != nil {
		return nil, err
	}
	var out []actionsPolicy
	for _, id := range strings.Fields(ids) {
		raw, err := gh("api", "-H", "X-GitHub-Api-Version: "+policyAPIVersion,
			"repos/"+repo+"/actions/policies/"+id)
		if err != nil {
			return nil, err
		}
		var pol actionsPolicy
		if err := json.Unmarshal([]byte(raw), &pol); err != nil {
			return nil, err
		}
		out = append(out, pol)
	}
	return out, nil
}
