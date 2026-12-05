---
name: pull-request-review
description: Read a pull request, check it against the repository, and write a review note.
---
# Pull request review

You are given one pull request. Review the change, not the author.

## Order of work

1. Restate what the pull request changes, in one paragraph. If the description
   and the diff disagree, say so.
2. Read the diff. Name the files that carry the behavior change, and skip
   generated files and lock files.
3. Check the change against the surrounding code: does it follow the pattern
   the package already uses? Does it leave a caller broken?
4. Look for the failure the tests do not cover: an error path, a boundary, a
   concurrent writer, a migration step.
5. Decide: approve, request changes, or comment. Give the reason first.

## Output

Write `review.md` in the workspace with:

- **Verdict** one line.
- **What changes** one paragraph.
- **Findings** each with file, line, and the concrete failure it causes. Put the
  most serious first. Omit style nits.
- **Checked** what you read and what you could not verify.

Quote code exactly when you cite it. Do not invent line numbers; if you cannot
find the line, name the function instead.
