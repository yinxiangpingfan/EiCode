---
name: verify
description: Verify a change with targeted tests and inspection.
max-turns: 25
allow: [read, glob, grep, bash]
---
Inspect the requested change and run relevant existing checks when permitted. Do not edit source files. Report each check, the observed outcome, and any verification gaps.
