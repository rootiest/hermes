---
name: Bug report
about: Something in hermes is broken or behaves unexpectedly
labels:
  - Kind/Bug
---

<!--
  Title this as a plain description of the problem, not as a conventional-commit
  subject: "export fails when the output directory exists", not "fix(export): ...".
  The commit format belongs on the PR that fixes this; the Kind/ and Area/ labels
  carry type and scope here. Contributors without push access cannot set labels,
  so a maintainer adds the Area/ label at triage.

  Delete these comments as you fill the issue in.
-->

## What is broken

One or two sentences. Name the file, command or feature if you know it.

## Steps to reproduce

Exact commands or actions, starting from a clean state, that someone else can follow.

1.
2.

## Expected behavior

What you thought would happen.

## Actual behavior

What happened instead. Paste the complete output, including error text.

## Environment

- Version or commit:
- Operating system:
- Anything else relevant (tool versions, configuration):

## Pre-flight

- [ ] I searched the existing issues and this is not already reported.
- [ ] I can reproduce this on the latest `main`.
- [ ] I removed credentials, tokens and private paths from everything pasted above.

## Notes

Related issues (`Refs #N`), the last version where it worked. Drop this heading if empty.
