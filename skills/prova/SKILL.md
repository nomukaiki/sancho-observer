---
name: prova
description: Prove that a code change works by publishing a Prova proof (test scenario plus evidence) linked to its pull request. Use after implementing or fixing something, before asking for review.
---

# Prove your change with Prova

Prova is where you publish proof that a change works: a test scenario with evidence,
linked to the pull request. Reviewers read the proofs instead of re-running your checks.
You use it through the `prova` MCP server.

## When

After you change behaviour that someone could check by hand (UI, API, CLI, data), and
before you ask for review. Publish one proof per scenario; a pull request usually has 1–5.
Skip pure refactors with no observable change and say so in the pull request.

## How

1. **Create the scenario** with `create_proof`: a title that names the behaviour, the
   preconditions, numbered steps (action and expected result each), the overall expected
   result, where it ran (`local`, `preview` with the URL people can open, or `ci`), the
   commit, and the pull request (`owner/name#123` or its URL).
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
6. **Share the link.** Every tool result includes the proof's URL. Prova keeps one comment
   on the pull request with all its proofs, so you don't need to post your own.

## Rules

- Only publish what you observed. Never mark a proof `passed` without running it.
- One behaviour per proof; keep titles specific ("Checkout rejects expired cards", not
  "Tests").
- Prefer a preview environment URL when the project has one, so reviewers can try it.
- Use `list_proofs` with the pull request to see what is already proven before adding more.
