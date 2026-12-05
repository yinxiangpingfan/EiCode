---
name: review
description: Review code for correctness, regressions, and missing tests without changing files.
mode: fork
allowed-tools: [read, glob, grep, review_diff]
---
By default, use `review_diff` to inspect both staged and unstaged changes to tracked files in the current worktree. When paths are specified, narrow the diff to those paths. Use `glob`, `grep`, and `read` to inspect the requested code, its callers, and relevant tests. Do not modify any files. Focus on concrete defects, behavioral regressions, and missing tests that matter for the change.

Report findings in order of severity with file and line references and explain the impact. If you find no issues, say so and mention what you could not verify.
