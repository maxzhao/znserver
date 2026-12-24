# Bundle contract vectors (`zennotes.bundle/v1`)

Normative prose: [`docs/bundles.md`](../../docs/bundles.md). These files are consumed unchanged by Go tests (`znserver`) and Python tests (Maxa `zenbundle`, `audio-qa`). Both implementations MUST pass every case.

| File | Content |
| --- | --- |
| `zenbundle.schema.json` | JSON Schema 2020-12 of the manifest field shape (§1.2). Necessary, not sufficient: uniqueness, cross-field, filesystem and recognition rules come from the cases. |
| `review.schema.json` | JSON Schema 2020-12 of `.zenbundle/review.json` (§2). |
| `scope-hash-vectors.json` | Scope-hash vectors (`canonical` string and `scopeHash`), file `sha256`/`sha16` digests and one `manifestVersion` vector. |
| `manifest-vectors.json` | Recognition/validation cases → `recognized`, `valid`, `error`, optional `items_exist` (`valid`, `bad_schema`, `bad_field`, `bad_path`, `nested_bundle`, not-a-bundle). |
| `review-marks-vectors.json` | `review`: `POST /api/bundles/review` cases including mutation-guard cases; `marks`: `POST /api/bundles/marks` cases. |

`zenbundle gate`/`record-ask` behavior is Python-only and is covered by the Maxa `zenbundle` Ability tests, which MUST consume `scope-hash-vectors.json` for byte-identical scope hashes.

## Fixture conventions

- `tree`: object mapping Vault-relative paths to content, materialized under a fresh temporary Vault root (parent folders created as needed):
  - JSON string → written verbatim as UTF-8 bytes.
  - `{"json": <value>}` → any valid JSON serialization of `<value>` (only used where `manifestVersion` is not asserted).
  - `{"raw_b64": "<base64>"}` → decoded raw bytes.
  - `{"pad_json": <value>, "bytes": N}` → compact serialization (`separators=(",",":")`, `ensure_ascii=False`) of `<value>`, then ASCII spaces until the file is exactly `N` bytes.
  - `{"symlink": "<target>"}` → symbolic link whose target is relative to the link's folder.
  - `null` (only inside `tree_overrides`) → the path is absent.
- `tree_overrides`: merged over the file's shared `fixture.tree` for one case.
- Macros, expanded recursively in any JSON value before use (including inside `{"json": ...}`, `pad_json`, `request`, `review_before` and `expect`):
  - `{"$repeat": ["<s>", n]}` → string `<s>` repeated `n` times.
  - `{"$items": n}` → array of `n` items `{"id":"i<k>","asset":"i<k>.wav","sha256":"<64 zeros>"}`, `k = 1..n`.
  - `{"$const": "<NAME>"}` → string value of `constants.<NAME>` in the same file.
- `review_before`: `null` = `.zenbundle/review.json` absent; object = written as JSON; `{"raw": "<text>"}` = written verbatim.
- Comparisons of `review` objects drop every `at` key at any depth. Absent optional keys (`note`, `ask_ref`) MUST be absent, not empty.
- Expected HTTP failures assert `status` and `code`, plus `reason` (409) or `error` (`bundle_invalid`). Success asserts `status` and, when present, the exact resulting `rev` / `review` / `marksRev` / `marks`.
- `expect.store_unchanged: true` → `.zenbundle/review.json` (and `log.jsonl`) bytes are identical before and after the request (absent stays absent). `expect.review_rev` → stored `rev` after a marks request (mark mutations never change `rev`).
- Request context: `defaults.context` applies unless a case `context` overrides a key; `context.headers` merge per header, `null` removes a header, `"$self"` is the server's own origin. `auth_mode`: `token` (an `AuthToken` is configured) or `noauth`. `credential`: `cookie` (valid session cookie) or `bearer` (valid `Authorization: Bearer`).
- `constants` lists the fixture digests used inline by cases, for readability and fixture self-checks.
- Platforms without symlink support skip cases tagged `"requires": ["symlink"]` and report the skip.
