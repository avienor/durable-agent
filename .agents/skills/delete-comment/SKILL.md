---
name: delete-comment
description: Sweep the Go comments of iona. Delete tautologies, fix stale ones, move decisions into ADRs.
disable-model-invocation: true
---

# Delete comment

Agents read this code, so a comment earns its place when it hands an agent a fact the code does not show. It keeps it when it gives:

- a value's meaning beyond its type: units, what zero means, which count or version;
- a concurrency or lifetime rule: who writes, when a channel closes, what to read after what;
- a contract the signature hides: errors, cancellation, partial results, order, what is stored;
- a fact about Telegram, OpenAI, SQLite, the OS, or an RFC;
- a reason, or an `ADR-NNNN` signpost.

A **tautology** is a comment whose every fact is already in the names, types, signature, test name, or the next few lines. A **stale** comment says something the code no longer does. An agent trusts it over the code, so stale is the costliest kind.

The scope is the whole repository unless the user names a path.

## Steps

1. **Inventory.** Run `go run ./scripts/comments list [path] > /tmp/comments.jsonl`. Each line holds `id` (`path:start-end`), `kind`, `target`, `trailing`, `lines` and `text`. Directives and the cgo preamble are already left out. Done when the file exists and you have reported its line count.

2. **Pick candidates.** Judge each comment in its own model call. The prompt holds the comment and about 15 lines of code around it, and asks two questions. Is every fact in it a tautology? Does it contradict the shown code? One comment per call is the rule. A model given a list of ids drifts and pins verdicts on the wrong lines. Run the tautology question twice, with two prompts or two models, and make a comment a candidate only when both say tautology. Every comment flagged as contradicting the code is a stale candidate. In the first sweep, single passes called anywhere from 31 to 611 of 846 comments tautologies, so treat every verdict as a lead. Done when every comment has both answers.

3. **Read every candidate yourself**, with the code line it sits on. Keep it if it carries any fact from the list above. Keep a comment whose loss would leave one member of a parallel group uncommented. For a stale candidate, read the code it describes and correct the comment, or delete it when the corrected text would be a tautology. Done when every candidate has a verdict you made after reading it.

4. **Delete.** Write the ids to delete, one per line, to a file. Run `go run ./scripts/comments delete <file>`. It writes nothing unless it finds every comment and every edited file keeps its tokens once comments are skipped. Then run `scripts/check`. Commit the deletions on their own. Done when `scripts/check` passes and the commit exists.

5. **Move decisions.** A comment records a decision when the decision is hard to reverse, surprising without context, and the result of a real trade-off. Extend the ADR in `docs/adr/` that already covers it, or write the next number in the existing ADRs' style. Leave the local rule in the comment and end it with `(ADR-NNNN)`. `scripts/check` fails when a referenced ADR is missing. A comment that excuses a shortcut goes to the user as a proposed issue, with the evidence. Done when every decision is in an ADR and every excuse is in front of the user.

6. **Report** comments seen, deleted, corrected and moved; net lines removed from `git diff --shortstat`; the commits; and any proposed issue.

When a change alters a contract, read the comments and the ADR text that describe it. The ADR check catches a missing ADR. Only reading catches a sentence that went stale.
