# katl-policy

`katl-policy` reads the agent policy in [`dev/agents/policy.toml`](../../dev/agents/policy.toml)
and the optional local override, and enforces the policy where agents start.
Run it as `scripts/katl-policy` from the checkout.

| Command | Result |
| --- | --- |
| `show` | The effective policy and its combined version, such as `r1+l2`. |
| `get NAME` | The model and effort of a tier, or of a Codex role as `codex.ROLE`, for scripts. |
| `check-spawn` | Reads a Claude Code `PreToolUse` hook payload on stdin. For an `Agent` call whose model differs from its tier's, prints a deny decision that names the expected model and the policy version. |

`check-spawn` maps `subagent_type` to its tier: `katl-main` to `main`;
`katl-architect` to `architect`; `katl-orchestrator` to `orchestrator`;
`katl-engineer`, `implementer` and `debugger` to `implement`; `katl-reviewer`
and `Plan` to `design-review`; `katl-journey` to `mechanical`; `verifier` to
`verifier`; `Explore` and `log-reader` to `search`. Other types pass.
`katl-engineer`, `implementer` and `katl-reviewer` may also run on a second
tier's model when the first line of the prompt
[declares the work](../../dev/agents/README.md#declare-a-second-tier). A spawn
that names no model is judged by the `model:` of its definition under
`.claude/agents/`, and passes when neither names one. Any failure to read the
policy or the payload allows the spawn and prints a warning, so a broken
policy never blocks every agent.

`KATL_POLICY_FILE` and `KATL_POLICY_LOCAL_FILE` replace the repository policy
and the override path, for tests.

`scripts/codex-role` runs `KATL_POLICY_BIN` in place of `scripts/katl-policy`
when it is set, so a test can supply a prebuilt binary.
