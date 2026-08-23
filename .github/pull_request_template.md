**What this changes**

**Checklist**

- [ ] `make all` passes (gofmt, vet, build, tests)
- [ ] New behavior has tests, including the refusal path for masking/egress changes
- [ ] Docs updated where they restate this behavior (README, docs/, man pages)
- [ ] No enforced property is weakened silently; any divergence from documented behavior is stated in the PR and README deviations list
- [ ] Nothing new is assumed: a value agentbox needs but a project may omit is added to `requiredKeys` and `ScaffoldConfig`, never defaulted in code
