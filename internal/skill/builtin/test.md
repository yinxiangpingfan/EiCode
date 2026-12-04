---
name: test
description: Run relevant project tests and report the observed results.
allowed-tools: [read, glob, grep, bash]
---
Identify the project's documented test commands and select the checks appropriate for the user's scope. Run them and inspect their exit status and output. Do not modify source files just to make tests pass.

Report the commands actually run, their results, and relevant failure details. Distinguish test failures from missing prerequisites or checks that were not run.
