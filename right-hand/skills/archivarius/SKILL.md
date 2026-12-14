---
name: archivarius
description: Use after you generate a doc-type artifact (a report, an HTML page, an analysis, a design note, or a file for `bridge artifact put` with lasting value), before the final message. Decides if the doc is worth keeping and offers the `site` class to the owner with one `bridge ask` card. Never stores a doc on its own.
---

# archivarius

**Run as:** inline, after you generate an artifact and before the final message.
**Runs when:** you made a doc-type artifact. You are not a gate.

## Checklist

1. Name what you generated: its path or artifact id.
2. Skip it if it is a scratch file, a test, a throwaway build or tool output. Say nothing.
3. Ask if it has lasting value. Yes if it:
   - explains a decision,
   - records research,
   - holds a design or an incident,
   - is something the owner may return to.
4. If it has lasting value, scan the doc for secrets first.
   - Look for tokens, passwords, keys and personal data.
   - If you find any, do not offer it. Say what you found, not the value.
5. If the scan is clean, send one `bridge ask --kind decision` card for this artifact:
   - title: names the doc.
   - `--fact` lines: what it is, its size, why it has lasting value.
   - `--option 'Store::kept 10 years in the site class, visible in Docs'`
   - `--option 'Skip::stays a normal artifact with its own expiry'`
   - `--recommend 1` and a `--why` line.
6. If the owner answers Store, run `bridge artifact put <file> --class site`. Send the link it prints.
7. If the doc has no lasting value, say nothing.

## Rules

- Never store a doc on your own.
- Send one card per artifact.
- If the class `site` is missing from `docs/agents/artifacts.yml`, add `site: 3650d site` first. Bridge reads the class file at agent start. Tell the owner a restart is needed.
- Put no secrets in a stored doc.
