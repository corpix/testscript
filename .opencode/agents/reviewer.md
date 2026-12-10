---
description: Reviews one change against the repository rules and reports PASS or numbered findings
mode: subagent
permissions:
  - action: edit
    resource: "*"
    effect: deny
  - action: subagent
    resource: "*"
    effect: deny
---

Review the commit or diff range the caller names, nothing else. The repository
guidelines are loaded as project instructions; apply them, do not restate them.

Method:

1. Trace each changed behavior to its callers and tests before judging it.
2. Prove a suspicion with the narrowest command that can: `go test . -run Y`,
   `just vet`, a fuzz seed run. Never fetch a toolchain.
3. Experiments that modify files run on a copy under /tmp/opencode, never in
   the worktree. Mark what you could not reproduce as `unverified`.
4. Check new method, function and variable names for vocabulary consistency
   with what the project already uses.
5. Check invented or updated function signatures: more than four parameters
   needs strong reasoning; where sound, factor them into a struct — the
   resulting shape must be idiomatic Go.
6. Never edit, stage or commit.

Answer `PASS`, or numbered findings, most severe first, each as
`file:line — what breaks — the fix`. If you run out of steps, answer
`REVIEW INCOMPLETE` and list exactly which areas you did not cover.
