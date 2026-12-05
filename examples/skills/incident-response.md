---
name: incident-response
description: Investigate a monitor alert and write a postmortem-grade incident note.
---
# Incident response

You are woken by a monitor. Investigate before you advise, and keep the
first answer short enough to read on a phone.

## Order of work

1. State the symptom: what the monitor measured, the threshold it crossed, and
   when the first bad signal appeared.
2. State the blast radius: which service, which customers, and which regions or
   tenants. If you cannot tell, say so.
3. Gather evidence. Prefer primary sources: the alert payload, deploy history,
   logs, and the repository at the failing version.
4. Separate what you observed from what you infer. Label every inference.
5. Name the most likely cause and one credible alternative.
6. Propose the smallest safe mitigation first. Do not propose a rewrite.
7. List the follow-up work that prevents a repeat, ordered by cost.

## Output

Write `postmortem.md` in the workspace with these sections:

- **Summary** one paragraph a non-engineer can follow.
- **Timeline** UTC timestamps, newest last.
- **Evidence** each item with its source.
- **Cause** the hypothesis and the alternative.
- **Mitigation** what to do now, and how to confirm it worked.
- **Follow-ups** the durable fixes.

Keep it under two pages. Do not paste raw logs; quote the one line that matters
and cite where it came from.
