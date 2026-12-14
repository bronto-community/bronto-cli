// Package cichecks backs the ruleset<->workflow tripwire: it verifies that
// every status check the branch-protection ruleset marks REQUIRED is
// actually produced by a job in a workflow under .github/workflows that runs
// on pull requests. This is the failure that wedged development after the #63 CI-hardening work — the ruleset required
// a check named "generate-clean" while ci.yml had renamed that job to
// "repo-gates", so every PR waited forever on a context that would never
// report (GitHub treats a missing required context as perpetually pending).
package cichecks

import (
	"slices"
	"strings"

	yaml "gopkg.in/yaml.v3"
)

// prTriggers are the events that run a workflow on a pull request (or in
// the merge queue), so its jobs can report a check that a PR waits on.
var prTriggers = []string{"pull_request", "pull_request_target", "merge_group"}

// WorkflowJobs returns the set of status-check job names a GitHub Actions
// workflow file can produce on a pull request: the job's `name:` when it
// sets one, else its id. A job with `name:` reports only under that name,
// so its id must not back a required check. A workflow that never runs on
// a pull request (schedule, tag push, workflow_call...) produces no checks
// a PR can wait on, so it returns an empty set.
func WorkflowJobs(workflowYAML []byte) (map[string]bool, error) {
	var wf struct {
		On   yaml.Node `yaml:"on"`
		Jobs map[string]struct {
			Name string `yaml:"name"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(workflowYAML, &wf); err != nil {
		return nil, err
	}
	jobs := map[string]bool{}
	if !slices.ContainsFunc(triggers(&wf.On), func(t string) bool { return slices.Contains(prTriggers, t) }) {
		return jobs, nil
	}
	for id, j := range wf.Jobs {
		if j.Name != "" {
			jobs[j.Name] = true
		} else {
			jobs[id] = true
		}
	}
	return jobs, nil
}

// triggers lists the events in a workflow's `on:`, which can be a single
// event, a list of events or a map keyed by event.
func triggers(on *yaml.Node) []string {
	switch on.Kind {
	case yaml.ScalarNode:
		return []string{on.Value}
	case yaml.SequenceNode:
		var out []string
		for _, n := range on.Content {
			out = append(out, n.Value)
		}
		return out
	case yaml.MappingNode:
		var out []string
		for i := 0; i < len(on.Content); i += 2 {
			out = append(out, on.Content[i].Value)
		}
		return out
	}
	return nil
}

// MergeJobs unions job sets, e.g. from several workflow files.
func MergeJobs(sets ...map[string]bool) map[string]bool {
	out := map[string]bool{}
	for _, s := range sets {
		for k := range s {
			out[k] = true
		}
	}
	return out
}

// BaseJob strips a matrix suffix from a status-check context to recover the
// check name of the job backing it: "test (ubuntu-latest)" -> "test". A
// matrix job's default check name is "<name> (<matrix values>)", where
// <name> is the job's `name:` or else its id; contexts without a matrix
// suffix are returned as-is.
func BaseJob(context string) string {
	if i := strings.Index(context, " ("); i >= 0 {
		return context[:i]
	}
	return context
}

// UnbackedChecks returns the required checks whose backing job is absent
// from jobs. An empty result means every required check maps to a real CI
// job. (It intentionally checks the backing job, not the exact matrix
// expansion: a renamed or deleted job — the wedge that actually happened —
// is fully caught, without brittle matrix-name reconstruction.)
func UnbackedChecks(required []string, jobs map[string]bool) []string {
	var bad []string
	for _, c := range required {
		if !jobs[BaseJob(c)] {
			bad = append(bad, c)
		}
	}
	return bad
}
