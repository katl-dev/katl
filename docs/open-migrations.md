# Open migrations

## Operation outcomes

Owner: `internal/installer/operation/completion.go`. `TestOnlyThisPackageEndsOperations` allows the callers below.

Left to move:

- `failConfigApplyRecord` in `internal/katlc/agent/generation_apply.go` sets `Terminal`, `Result` and `RecoveryRequired` itself. It moves with [#1914](https://github.com/katl-dev/katl/issues/1914).
