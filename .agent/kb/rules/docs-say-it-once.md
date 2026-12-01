---
name: docs-say-it-once
description: write for a capable reader; say each thing once in the sentence you would write to a colleague, with no over-explaining or twisted wording
scope: docs
sources: [README.md, docs, MIGRATING.md, CONTRIBUTING.md, site/README.md, tools/site]
check: none
updated: 2026-12-01
---

# Say each thing once, in the sentence you would write to a colleague

The reader is a capable developer. State the default, the command or the limit directly. Don't
define what they already know, explain the same thing twice, or give a reason they won't act on.
Don't twist a sentence to avoid a plain statement.

| Not this | This |
|---|---|
| If nobody chose a network mode for a box, the box is now filtered instead of open. | Boxes now use filtered networking unless you choose another mode. |
| An owner's reverse consumers are the packages that use its code. You choose the scope yourself: the Makefile does not select it from the files you changed. | Pick the scope yourself. The Makefile doesn't infer it from your changes. |
| The agent sees the names but can't read or change what's inside. | The agent can see that these files exist, but can't read or change what's in them. |
| The box gets a decoy under the same name. | Inside the box, the `GH_TOKEN` environment variable is set to a fake value. |
| Databases run next to the box. `coop init` asks which ones your project needs. | Databases run in their own containers, separate from the box. `coop init` offers to add Postgres and Redis. |

**Why:** on 2026-11-04 the owner rejected the first simple-English pass over the Markdown docs:
"this is not simple english, it's trickery wording, good text is something a human will read
easily, we don't need to over-explain, explain the same thing multiple times". That pass told
writers to keep every fact, put one idea in each sentence and explain internal terms. The docs came
out longer, choppier and talking down to the reader.

**How to apply:**
- Cut before you reword. If a sentence doesn't change what the reader does or decides, delete it.
- Replace a vague stand-in word ("names", "by name", "name it", "covers", "decoy", "next to",
  "asks") with what the reader actually sees or does: the command, the file, the value. Before
  showing a rewrite, search it for "name" and check every hit.
- Use the literal technical term, not a metaphor or idiom for it: "the context window fills up", not
  "runs out of room"; "merge", not "bring in"; "assigns", not "hands"; "unattended", not "on its own".
- Don't describe what the product does on its own ("co:op reminds you", "asks you to confirm"):
  the reader finds out when it happens.
- Put advice before the step it applies to, and one link per destination: a section's closing
  arrow link makes an inline link to the same page redundant.
- A pass covers every sentence, including the ones you kept. Reread each as a new reader before
  showing it.
- Say a fact in one place and link to it from elsewhere.
- Join fragments that belong together. Natural is the goal, and short sentences alone don't get
  there.
- A plainer doc usually comes out shorter. If a rewrite grew, it is probably over-explaining.
- Keep commands, limits, security promises and warnings about billing, deletion and data loss. An
  API reference keeps every field and rule.
- Match the owner's own writing: the opening of `README.md` and the approved sample in
  [[cli-text-is-plain-english]].

## Changelog
- 2026-11-04 — created. Swept the 14 Markdown files the first pass rewrote, plus the README; the
  second pass in task 2026-11-04-rewrite-the-public-markdown-docs-in-simple-engli rewrites them to
  this rule.
- 2026-12-01 — added vague stand-in words, self-evident behavior, advice order and duplicate links,
  from the owner's line-by-line pass over site/docs.html (The idea through Toolchain and services).
  Fixed those sections in place; the rest of docs.html is still unswept.
- 2026-12-01 — added the literal-term rule after "runs out of room"; swept all of docs.html for
  idioms (17 fixed) and for "name" stand-ins (10 fixed). The other site pages are still unswept.
