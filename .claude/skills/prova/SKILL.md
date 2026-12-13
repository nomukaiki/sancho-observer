---
name: prova
description: Use after any change to UI, pages, routes, screens or user-visible behaviour, before opening or reporting a PR as ready. Capture and publish a Prova proof (scenario run for real, screenshots and evidence) and add a Proof section with it to the PR description.
---

# Prove your change with Prova

Prova is where you publish proof that a change works: a test scenario with evidence,
linked to the pull request. Reviewers read the proofs instead of re-running your checks.
You use it through the `prova` MCP server (or over HTTP, see the end).

## When

Any change that affects UI or user-visible behaviour is not ready until a Prova proof is
published and linked in the PR, with a Proof section in the PR description. That covers components, pages, routes, screens, styles,
copy, and API, CLI or data behaviour someone could check by hand. Publish the proof
before you open the pull request or report it as ready, not when someone asks for one.
Publish one proof per scenario; a pull request usually has 1–5. Skip pure refactors with
no observable change and say so in the pull request.

## How

1. **Create the scenario** with `create_proof`: a title that names the behaviour, the
   preconditions, numbered steps (action and expected result each), the overall expected
   result, where it ran (`local`, `preview` with the URL people can open, or `ci`), the
   commit, and the pull request (`owner/name#123` or its URL). When CLAUDE.md or AGENTS.md
   has a "Prova app for this repository" line, set `app` to the id it gives, so the proof
   goes to that application.
2. **Run it for real.** Do the steps against the running app. Don't describe what should
   happen; record what did happen.
3. **Attach evidence** to the step it shows:
   - screenshots and small files (up to 8 MiB) with `add_evidence` (base64 content);
   - API calls with `add_evidence` kind `http_exchange` (method, URL, status, bodies;
     never include credentials — Authorization and Cookie headers are dropped anyway);
   - logs and short explanations with `add_evidence` kind `log` or `note`;
   - videos and large files with `start_upload`, then run the command it returns (the
     `prova upload` CLI or curl). It resumes if interrupted; check with `get_upload_status`.
4. **Flag the data.** Set `data_source: synthetic` on every item that only uses test,
   seeded or fake data. Anything not flagged makes the whole proof "possibly sensitive".
   Use `production` if real customer data is visible, and prefer re-recording with
   synthetic data.
5. **Set the result** with `set_proof_status`: `passed`, `failed` (say what broke) or
   `blocked` (say what stopped you). A failed proof is useful: publish it and fix the bug.
6. **Add a Proof section to the pull request description.** `set_proof_status` returns
   `pull_request_section`: Markdown that starts with `## Proof` and holds each proof's link
   and status, its screenshots embedded and its videos linked. Put it in the description
   (`gh pr create --body`, or edit the existing description), replacing any earlier
   `## Proof` section, and refresh it with `get_pull_request_section` whenever proofs
   change. Always do this, even when Prova also comments on the pull request: that comment
   only appears on repositories where the Prova GitHub App is installed. Only synthetic
   screenshots and videos are embedded; the rest stays in Prova behind sign-in.

## Review comments

Reviewers comment on proofs in Prova, often pinned to a point on a screenshot. When asked to
address the comments on a proof ("Use Prova to read the review comments on proof <id>…"):

1. `list_comments` with the proof id returns the open threads. A thread with `image` and
   `pin` points at a spot on that screenshot (`pin.description` says where; open
   `image.url` to look).
2. Make the changes they ask for.
3. `resolve_comment` on every thread you addressed. Reply with `reply_to_comment` only when
   needed: you disagree, cannot do what it asks, or need to ask something. Re-run the scenario and update the proof's evidence
   when the screenshots changed.

## Reviewed proofs

People review proofs in Prova, as on a pull request; `get_proof` and `list_proofs` show
`review` (`verdict`, `reviewer`, `note`). `approved` needs nothing; `changes_requested` means
the code needs work; `rejected` means the proof does not show the change works (wrong
scenario, missing or unconvincing evidence). A reviewed proof never changes: `update_proof`,
`set_proof_status` and `add_evidence` refuse it. Closing a proof (`closed`) is separate from
review. When asked to address a proof that was sent back ("Proof <id> was sent back in Prova…"
or "…was rejected in Prova…"), including from a Prova comment on a pull request you are
working on (it starts with `<!-- prova:handoff -->` and is posted by Prova's GitHub App):

1. `get_proof` for `review.verdict`, `review.note` and `next_step` (what to do), and
   `list_comments` for the open comments.
2. Make the changes the review asks for.
3. `create_proof` with `supersedes` set to the reviewed proof's id. Without `app` or
   `pull_requests` it keeps the reviewed proof's. Run the scenario again, attach fresh
   evidence and set the status, as for any proof.
4. `resolve_comment` on the reviewed proof's threads you addressed (reply only when you
   disagree or cannot do what it asks), and refresh the pull request's `## Proof` section.

## Rules

- Only publish what you observed. Never mark a proof `passed` without running it.
- One behaviour per proof; keep titles specific ("Checkout rejects expired cards", not
  "Tests").
- Prefer a preview environment URL when the project has one, so reviewers can try it.
- Use `list_proofs` with the pull request to see what is already proven before adding more.
- Set `commit_sha` to the commit you tested (`git rev-parse HEAD`), so the proof check before
  pull requests and the reviewer can see it matches the code.

## Without the MCP tools

If the `prova` tools are not loaded (for example a cloud session whose working directory
is outside the repository), call the same server over HTTP. Each request stands alone: no
`initialize`, no session. `PROVA_URL` is the deployment (`https://nomukaiki.prova.observer` for
this team) and `PROVA_TOKEN` is the agent token, both from the environment.

```sh
prova_call() {  # prova_call TOOL 'JSON arguments'
  curl -sS "${PROVA_URL:-https://nomukaiki.prova.observer}/mcp" \
    -H "Authorization: Bearer $PROVA_TOKEN" \
    -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' \
    -H 'MCP-Protocol-Version: 2025-11-25' \
    -d "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"tools/call\",\"params\":{\"name\":\"$1\",\"arguments\":$2}}"
}
prova_call list_proofs '{"repository":"owner/name","pull_request_number":123}'
prova_call get_pull_request_section '{"repository":"owner/name","number":123}'
```

Use `"method":"tools/list"` once to read the tools' parameters. For large screenshots,
write the JSON body to a file and pass `-d @body.json`. The `prova` command-line client
(`prova proof create --file proof.json`, `prova upload`) uses the same two variables.

Never ask for the token, print it, or write it to a file. If `PROVA_TOKEN` is not set, tell
the person to set it in their environment and stop.
