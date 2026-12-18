# GitHub triage

This BONNIE project uses a host-supplied Go worker, not a chat prompt.
Only `poll-prs` dispatches are accepted. `internal/triage/plan.go` defines
policy, `internal/triage/executor.go` executes the saved plan, and
`triage.yaml` configures the decision model, thresholds, labels and comments.
