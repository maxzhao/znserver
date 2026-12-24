# Preview bundles (`zennotes.bundle/v1`) protocol

Status: frozen contract for implementation (V2). Server (`znserver`), web client (`zennotes`) and the Maxa `zenbundle` Ability MUST implement this document byte-compatibly. Machine-checkable vectors live in [`testdata/bundles/`](../testdata/bundles/README.md); when prose and vectors disagree, fix the defect in both before shipping.

Trust boundary: single-user private deployment. The server proves *which bytes* a decision was bound to; it does not cryptographically prove that a human clicked. Pages inside a bundle are untrusted content.

Terminology: *Vault path* = Vault-relative POSIX path. *Project root* (`<project_root>`) = registered project root in multi-project mode, or the parent of `.maxa/` in standalone servers whose real Vault basename is `.maxa` (absent for standalone Vaults not rooted at `.maxa/`). *Bundle dir* = Vault path for bundles inside `.maxa/`, or canonical project-relative POSIX path (`canonical_rel_dir`, no leading/trailing `/`) for bundles outside `.maxa/` in `<project_root>`. *Manifest id* = `<bundle dir>/zenbundle.json`, the canonical bundle identifier returned by every API; `/api/bundles/*` and `preview-url` also accept `.maxa/<Vault path>/zenbundle.json` when `<project_root>` is configured (§3). `sha256(x)` = lowercase 64-hex SHA-256 of raw bytes; `sha16(x)` = its first 16 hex characters. Lengths are Unicode code points. Times (`at`, `expiresAt`) are Unix epoch milliseconds unless stated.

## 1. Manifest

### 1.1 Recognition

A folder is a bundle when all rules hold; the first failing rule (in this order) determines the error:

| # | Rule | Failure |
| --- | --- | --- |
| 1 | The folder directly contains a regular file named exactly `zenbundle.json` (case-sensitive). The folder is neither the Vault root nor `<project_root>`. | Not a bundle (no error) / root dir: `bad_path` |
| 2 | File ≤ 262144 bytes; valid UTF-8 without BOM; exactly one JSON object; no duplicate object keys at any depth; `schema == "zennotes.bundle/v1"`. | `bad_schema` |
| 3a | Document matches the strict field schema in §1.2 (unknown keys, missing keys, types, limits, cross-field rules). | `bad_field` |
| 3b | Every bundle-relative path field (`entry`, `source`, `icon`, `preview`, `items[].asset`) passes §1.3 lexically and on the filesystem; `doc` passes §1.3 project-relative rules lexically. | `bad_path` |
| 4 | No ancestor folder (below the Vault root or `<project_root>`, checked on both lexical and canonical real paths) is itself a valid bundle. | `nested_bundle` |
| 5 | Inside the Vault: the manifest and bundle dir are visible under Vault visibility (`excludedPaths`, unconditional private bundle paths in §2, no dot-directory segment). Outside the Vault: the real bundle dir stays strictly inside `<project_root>`, outside `.maxa/`, with a valid §1.3 `canonical_rel_dir`. | Not a bundle (404 everywhere) |

An invalid manifest is shown as ordinary JSON with its error code; it never gets preview or review endpoints. Within a valid outer bundle, an inner `zenbundle.json` is ordinary bundle content reported with `nested_bundle`.

### 1.2 Fields (strict)

```jsonc
{
  "schema": "zennotes.bundle/v1",          // required, exact
  "title": "string 1..120",                // required
  "description": "string 0..500",          // optional
  "entry": "path ending .html",             // optional; ASCII case-insensitive suffix
  "source": "path",                         // optional; provenance only (domain manifest)
  "icon": "image path",                     // optional; bundle-relative image path (§1.3, §1.4)
  "preview": "image path",                  // optional; bundle-relative image path (§1.3, §1.4)
  "tags": ["trimmed 1..64"],               // optional; 0..32 non-empty trimmed strings
  "doc": ".maxa/specs/foo.md",              // optional; project-relative safe path (§1.3)
  "items": [                                // required (1..200 entries), EXCEPT may be omitted or [] when entry is non-empty and review is omitted
    {
      "id": "^[a-z0-9][a-z0-9_.-]{0,63}$",  // required, unique within the bundle
      "asset": "path",                      // required
      "sha256": "^[0-9a-f]{64}$",          // required, full digest written by the producer
      "label": "string 1..120",             // optional
      "kind": "audio|image|video|sprite|model|file", // optional, default by extension (§1.4)
      "review": "required|reference",       // optional; allowed only when top-level review exists; default required
      "duration_ms": 0,                     // optional, integer >= 0
      "cues": [ { "start_ms": 0, "label": "string 1..60" } ] // optional, 1..16 entries, effective kind audio|video only
    }
  ],
  "review": {                               // optional
    "purpose": "release|final",            // required
    "label": "string 1..120",              // required
    "decisions": ["approve", "revise", "reject"],   // required, unique, non-empty subset, MUST contain approve
    "note_required": ["revise", "reject"]          // required, unique subset of decisions (may be [])
  }
}
```

Cross-field rules (`bad_field`):
- `entry`, when present, ends with `.html` (ASCII case-insensitive).
- `icon` and `preview`, when present, MUST have an image extension per §1.4 (`kind == "image"`, ASCII case-insensitive).
- `description`, when present, is `0..500` runes.
- `tags`, when present, is an array of `0..32` strings; each tag MUST equal its trimmed value (`s == trim(s)`) and have length `1..64` runes.
- `items`: when `entry` is non-empty AND `review` is omitted, `items` MAY be omitted or `[]`. Whenever `review` is present or `entry` is omitted, `items` MUST be present with `1..200` valid items; with `review` present, at least one item MUST have effective review `required`.
- Cue `start_ms` is integer ≥ 0 and ≤ `duration_ms` when declared. Integers are JSON numbers without fraction or exponent. Audio items MUST use concrete variant ids (e.g. `charge_warn_1`), never a group id; the server cannot detect groups, so producers own this rule.

Asset/entry/icon/preview *existence* is live state, not validity: a missing file keeps the bundle valid and reports `exists: false` for items (§3.2); a missing item cannot be decided and fails `gate`.

### 1.3 Path rules

**Bundle-relative paths** (`entry`, `source`, `icon`, `preview`, `items[].asset`): non-empty path relative to the bundle dir, ≤ 1024 UTF-8 bytes, split on `/`. Every segment MUST be non-empty, not `.` or `..`, not start with `.`, not equal `__zen`, and contain no `\`, `:`, U+0000–U+001F or U+007F. A leading `/` yields an empty first segment. On the filesystem, the resolved real path (symlinks followed, including the nearest existing prefix when the target does not yet exist) MUST stay strictly inside the bundle's own real directory with no hidden/reserved resolved segments; a symlink escape or dangling symlink is `bad_path`. `source` existence is not checked.

**Project-relative `doc` path**: non-empty path ≤ 1024 UTF-8 bytes, split on `/`. Every segment MUST be non-empty, not `.` or `..`, not equal `__zen`, and contain no `\`, `:`, U+0000–U+001F or U+007F. A leading `.maxa` segment is permitted ONLY when followed by at least one segment (bare `.maxa` is rejected); no other segment may start with `.` (rejecting `.env`, `.git`, `.zenbundle`, `.zennotes`, etc.). `doc` is validated lexically only; existence is not checked.

### 1.4 Kind inference (lowercased extension)

| kind | extensions |
| --- | --- |
| audio | `.wav .ogg .oga .mp3 .flac .m4a .opus` |
| image | `.png .jpg .jpeg .gif .webp .avif .svg` |
| video | `.mp4 .webm .mov` |
| model | `.glb .gltf` |
| file | anything else (`sprite` is never inferred) |

### 1.5 Derived values

- `manifestVersion = sha256(zenbundle.json bytes)`.
- Required ids = ids whose effective review is `required`, only when `review` exists.
- **Scope hash** (frozen): `canonical = purpose + "\n" + join(sort_bytewise(required_ids), "\n")`, encoded UTF-8, no trailing newline; `scopeHash = sha256(canonical)`. Sorting is ascending by raw byte value (ids are ASCII: `-` < `.` < digits < `_` < letters). No `review` → `scopeHash = null`.

Example: purpose `release`, required `y`,`x` → canonical `"release\nx\ny"` → `92d00357acb6ad36d7dab83926a72c878861572e2e99fd67cca086170d21d88e`.

## 2. Authoritative review store

Review state is written only by `znserver` and Maxa `zenbundle record-ask` (Agents never read or edit store files directly). The physical store directory `<store_dir>` is chosen by whether `bundle_real_dir` lies inside `vault_real_dir` (`.maxa/`):

- **In-Vault bundle** (`bundle_real_dir` inside `vault_real_dir`, including bundles addressed via `.maxa/...` or symlinks resolving into `.maxa/`): `<store_dir> = <bundle_real_dir>/.zenbundle/`.
- **Cross-plane project-root bundle** (`bundle_real_dir` inside `project_real_root` and outside `vault_real_dir`):
  - `canonical_rel_dir` = POSIX `/` relative path from `project_real_root` to `bundle_real_dir` (no leading or trailing `/`).
  - `key = sha256("v1:" + canonical_rel_dir)[:32]` (32 lowercase hex chars).
  - `<store_dir> = <vault_real_dir>/artifacts/bundles/<key>/`.

| File | Role |
| --- | --- |
| `<store_dir>/meta.json` | Redirected store only (`0600`): `{"v":1,"rel_dir":"<canonical_rel_dir>"}`. Atomically initialized on the first locked init of `<store_dir>` and verified on every read and write. Any mismatch, wrong `v`, malformed JSON, symlink, or missing `meta.json` alongside an existing `review.json` fails closed with `review_corrupt` (HTTP 500) without modifying store files. |
| `<store_dir>/review.json` | Single authoritative commit point (`0600`, schema: `testdata/bundles/review.schema.json`), written by atomic temp+`fsync`+rename followed by `fsync(<store_dir>)`. |
| `<store_dir>/log.jsonl` | Derived audit log (`0600`); one JSON line appended via single `O_APPEND` write and `fsync` **after** a successful `review.json` commit and directory `fsync`. A log failure is logged server-side and never rolls back the commit. |
| `<store_dir>/.lock` | Exclusive `flock(2)` lock file (`0600` regular file, NEVER unlinked) held for every read-modify-write in both Go (`unix.Flock` on Unix / `LockFileEx` on Windows, plus an in-process striped mutex per physical store) and Python (`fcntl.flock`, never `fcntl.lockf`). |

**Anti-symlink / TOCTOU**: Every directory hop (`artifacts` → `bundles` → `<key>`, or `.zenbundle`) and every store file (`meta.json`, `review.json`, `log.jsonl`, `.lock`) is opened through `os.OpenRoot` + `Lstat` + `O_NOFOLLOW` (Go) or `O_NOFOLLOW` + `(st_dev, st_ino)` verification (Python). Symlinks or non-regular files fail closed.

Absent `review.json` (when `meta.json` is either absent with no `review.json`, or valid for redirected stores) is equivalent to `{"v":1,"rev":0,"scope":null,"note":"","items":{},"drafts":{}}`. An unreadable or schema-invalid `review.json` or mismatched `meta.json` is `review_corrupt` (500 on read and write); it is never overwritten or reset implicitly.

```jsonc
{
  "v": 1,
  "rev": 7,                                            // committed review mutations
  "scope": {"hash": "<64hex>", "purpose": "release"},  // or null
  "note": "bundle note, 0..500",
  "items": {                                           // decisions, required items only
    "<id>": {"decision": "approve|revise|reject", "sha256": "<64hex live at commit>",
             "note": "0..500, optional", "via": "host|ask", "ask_ref": "1..200, required iff via=ask",
             "at": 1764700000000, "marks": [ /* snapshot of the item's draft marks at commit */ ]}
  },
  "drafts": { "<id>": {"marksRev": 3, "marks": [ /* Mark */ ]} }
}
```

Mark: `{"id": "<uuid>", "by": "user|page", "note": "1..200", "at": ms, start_ms?, end_ms?, compareWith?, frame?, x?, y?, z?, w?, h?}`.

`rev` increments by exactly 1 per committed `decide`, `clear`, `confirm-scope`, `note` or `record-ask`. Mark mutations do not change `rev`; they increment only `drafts[id].marksRev` (absent draft ⇒ `marksRev` 0).

Log line: `{"v":1,"rev":N,"op":"decide|clear|confirm-scope|note|record-ask","at":ms,"via":"host|ask", ...}` with `item`, `decision`, `sha256` for `decide`; `item` for `clear`; `scopeHash` for `confirm-scope` and for a `decide` that adopted a scope; `items:[{id,decision,sha256}]` for `record-ask`. A `record-ask` audit line may include a top-level `ask_ref` as the default; each item includes its own `ask_ref` when it differs from that default or when no top-level `ask_ref` is present.

**Unconditional private bundle path protection (`IsBundlePrivatePath`)**: `.zenbundle` (at any depth), `artifacts/bundles` (and `artifacts/bundles/...`), and `tmp/zenbundle` (and `tmp/zenbundle/...`) — normalized across backslashes, leading `/`, `./`, `..`, and ASCII case — are unconditionally excluded and pruned regardless of `vault.json` `excludedPaths` edits or negation rules. They are rejected (`404`) by `/api/assets/raw`, asset listings, preview routes, symlink resolution, and every Vault listing; changes under these paths are not broadcast by the watcher and do not invalidate the link index. Sibling paths outside those exact prefixes (e.g. `artifacts/public/...`, `tmp/other/...`, `notes/artifacts/bundles/...`) remain governed by normal Vault visibility. Clients refetch `/api/bundles/info` after their own writes and on visibility change.

## 3. Authenticated API

All routes are under `/api` (and `/p/<slug>/api` in multi-project mode), behind `requireAuth`.

**Path addressing (`.maxa/` and `<project_root>`)**: `/api/bundles/info`, `/api/bundles/preview-url`, `/api/bundles/review`, and `/api/bundles/marks` resolve `manifest` (and `html` in `preview-url`) as follows:
1. Paths prefixed with `.maxa/` resolve relative to `<project_root>` into `<vault_root>` (requiring `<project_root>` to be configured and `.maxa` to match the active Vault), enforcing Vault visibility and normalizing the returned `manifest` id to `<vault_rel_dir>/zenbundle.json`.
2. Other paths resolve in `<vault_root>` first for backward compatibility with Vault-relative callers. If an entry exists at that path in `<vault_root>` (even if excluded or invalid), it is handled strictly in the Vault plane and never falls back to `<project_root>`.
3. If absent from `<vault_root>` and `<project_root>` is configured, the path falls back to `<project_root>`. Real paths MUST stay strictly inside `<project_root>` (symlinks resolving into `.maxa/` are routed through Vault visibility and `.zenbundle/` storage), and every bundle `entry`/`items[].asset`/`icon`/`preview` real path MUST stay strictly inside the bundle's own real directory.

### 3.1 Capabilities

`GET /api/capabilities` adds `"bundles": {"preview": true, "review": <bool>}`; `review` is `true` iff an `AuthToken` is configured. With `review: false`, `POST /api/bundles/review` and `POST /api/bundles/marks` return `403 review_requires_auth` before any other check.

### 3.2 Read

- `GET /api/bundles` → `{"status": "loading|ready|error", "bundles": [{"manifest", "title", "entry", "valid", "error"}]}`. Lists every visible `zenbundle.json` candidate (`title`/`entry` null when unavailable; `error` null when valid). `loading` means the initial scan is running and MUST NOT be interpreted as "not a bundle".
- `GET /api/bundles/info?manifest=<id>` validates on demand (independent of index state) →

```jsonc
{"manifest": "...", "manifestVersion": "<64hex>", "bundle": { /* parsed manifest */ },
 "scopeHash": "<64hex>|null", "scopeOk": true,
 "items": [{"id": "x", "kind": "audio", "review": "required|reference|null",
            "manifestSha256": "<64hex>", "sha256": "<live 64hex|null>", "exists": true}],
 "review": { /* review.json content or default */ }}
```

`scopeOk` = no `review` section, or stored `scope` is null, or `scope.hash == scopeHash`. Live `sha256` reflects current bytes on every request (implementations MAY cache by file identity/size/mtime/ctime and MUST recompute on change). Errors: `404 bundle_not_found`, `422 bundle_invalid` (`{"code":"bundle_invalid","error":"<manifest code>"}`), `500 review_corrupt`.

### 3.3 Mutation guard (every `POST /api/bundles/*`)

1. `Content-Type: application/json` and `X-Zen-Request: 1`, else `403 csrf_header_required`.
2. `Origin` present: MUST be the server's own origin or an origin explicitly listed in `ZENNOTES_ALLOWED_ORIGINS`; `null` and wildcard (`*`) allowance never qualify → `403 origin_rejected`.
3. `Origin` absent: allowed only with a valid `Authorization: Bearer` token (CLI); a session cookie alone is rejected (`403 origin_rejected`). In no-auth mode, `preview-url` without `Origin` is allowed.
4. CORS preflight for allowed origins MUST list `X-Zen-Request` in `Access-Control-Allow-Headers`.

Rejected requests write nothing.

### 3.4 `POST /api/bundles/preview-url`

Body `{"manifest": "<id>"}` or `{"html": "<Vault or project-relative path of .html>"}` (exactly one) → `{"root": "<base>/preview/<token>/", "url": "<root><rel>?v=<sha16>" | null, "expiresAt": ms}`. Both `{"manifest": "..."}` and `{"html": "..."}` follow §3 addressing (`.maxa/...`, Vault-first, then `<project_root>` fallback).

- `manifest`: token kind `bundle`, scope = bundle dir (with `"root":"project"` for bundles outside `.maxa/`); `url` = entry with its live `sha16`; `null` without `entry` or when the entry file is missing.
- `html`: preserved alongside `manifest` for standalone HTML previews. Inside a valid bundle → same as `manifest` with `url` pointing at that file. Otherwise token kind `file`, scope = the file's parent folder (with `"root":"project"` when outside `.maxa/`), which MUST have ≥ 2 segments (`drafts/x/page.html` or `games/x/page.html` OK; `page.html`, `drafts/page.html`, `games/page.html` → `422 scope_too_broad`). Missing/invisible/symlink-escaping → `404 not_found`; not `.html` → `422 not_html`.

### 3.5 `POST /api/bundles/review`

Common body `{"op", "manifest", "rev"}`. Bundle without `review` → `422 review_not_enabled`. Success → `200 {"rev": N, "review": {...}, "manifestVersion": "..."}`.

| op | Extra fields | Effect |
| --- | --- | --- |
| `decide` | `manifestVersion, scopeHash, item, decision, note?, expectedAssetHash, marksRev` | `items[item] = {decision, sha256: live, note, via:"host", at, marks: drafts[item].marks or []}`; an absent or whitespace-only `note` is stored absent (never `""`). |
| `clear` | `item` | Remove `items[item]` (removing an absent decision still commits). |
| `confirm-scope` | `scopeHash` | When `scopeHash` equals the live scope hash: `scope = {hash, purpose}` and drop decisions for ids no longer required; else `409 scope_changed`. |
| `note` | `note` (0..500) | Set the bundle note. |

Pre-lock validation (first failure wins): body shape → `400 bad_request`; bundle → `404 bundle_not_found` / `422 bundle_invalid`; `422 review_not_enabled`; `decide`/`clear` unknown item → `422 item_not_found`, reference item → `422 item_not_reviewable`; `decide` decision not in `review.decisions` → `422 decision_not_allowed`; decision in `note_required` with blank (whitespace-only or absent) note → `422 note_required`; any note over its limit → `422 too_long`.

`decide` in-lock checks re-read manifest, asset and `review.json` under the lock; the first failure returns `409 {"code":"conflict","reason":"<reason>","review":{...current}}`:

1. `rev` ≠ stored → `rev`
2. `manifestVersion` ≠ live → `manifest_changed`
3. `scopeHash` ≠ live scope hash → `scope_changed`; stored `scope` non-null and ≠ live hash while `items` is non-empty → `scope_changed`; otherwise (null scope, or empty `items`) the live scope is adopted.
4. `manifest.items[item].sha256`, `expectedAssetHash` and the in-lock full SHA-256 of the asset are not all equal, or the asset is missing → `asset_changed`
5. `marksRev` ≠ `drafts[item].marksRev` (0 if absent) → `marks_changed`

`clear`, `confirm-scope` and `note` check `rev` in-lock (`409 reason rev`); `confirm-scope` then applies its own scope rule. After all checks: verify/init `meta.json` (redirected store), write `review.json` atomically + `fsync(<store_dir>)`, then append and `fsync` `log.jsonl`.

### 3.6 `POST /api/bundles/marks`

Body `{"manifest", "item", "op": "add|update|delete", "markId": "<uuid>", "note", "by": "user|page", start_ms?, end_ms?, compareWith?, frame?, x?, y?, z?, w?, h?}` (`delete` needs only `manifest`, `item`, `op`, `markId`). Requires a `review` section (`422 review_not_enabled`); applies to required and reference items. Success → `200 {"item", "marksRev", "marks"}`.

`markId` MUST be a canonical lowercase UUID (`8-4-4-4-12` hex) and `by` ∈ `user|page`, else `400 bad_request`. Per effective kind (any other positional field → `422 bad_mark`):

| kind | Fields |
| --- | --- |
| audio, video | `start_ms` required integer ≥ 0; `end_ms` optional integer ≥ `start_ms`; both ≤ `duration_ms` when declared; audio only: `compareWith` optional id of another item in the bundle. |
| image | none, or all of `x, y, w, h`: finite numbers normalized to the image, `x, y ≥ 0`, `w, h > 0`, `x+w ≤ 1`, `y+h ≤ 1`. |
| sprite | as image, plus optional `frame` integer ≥ 0. |
| model | none, or all of `x, y, z` finite numbers (model space). |
| file | none. |

`note` 1..200 code points (blank → `422 bad_mark`, longer → `422 too_long`). At most 8 marks per item (`422 too_many_marks`).

Idempotency: `add` of an existing `markId` with identical fields (ignoring `at`) → 200, no change; different fields → `422 mark_conflict`. `update` of an unknown `markId` → `404 mark_not_found`. `delete` of an unknown `markId` → 200, no change. Only changing operations increment `marksRev` and write `review.json` (no log line).

### 3.7 Error codes

| HTTP | `code` | Meaning |
| --- | --- | --- |
| 400 | `bad_request` | Malformed JSON, missing/extra/mistyped request fields, bad `markId`/`by`. |
| 401 | (plain `unauthorized`) | Existing `requireAuth`. |
| 403 | `review_requires_auth` | No-auth deployment; review/marks writes disabled. |
| 403 | `csrf_header_required` | Missing `X-Zen-Request: 1` or non-JSON content type. |
| 403 | `origin_rejected` | `Origin: null`, wildcard-only, unlisted origin, or no `Origin` without bearer. |
| 404 | `bundle_not_found` | `manifest` is not a visible `zenbundle.json`. |
| 404 | `not_found` | `html` missing or invisible. |
| 404 | `mark_not_found` | `update` of an unknown mark. |
| 409 | `conflict` + `reason` | `rev`, `manifest_changed`, `scope_changed`, `asset_changed`, `marks_changed`. |
| 422 | `bundle_invalid` + `error` | `error` ∈ `bad_schema`, `bad_field`, `bad_path`, `nested_bundle`. |
| 422 | `review_not_enabled`, `item_not_found`, `item_not_reviewable`, `decision_not_allowed`, `note_required`, `too_long`, `bad_mark`, `too_many_marks`, `mark_conflict`, `scope_too_broad`, `not_html` | §3.4–3.6. |
| 500 | `review_corrupt`, `review_write_failed` | Store unreadable / commit failed (nothing committed). |

JSON error bodies are `{"code": "...", "message": "<human text>"}` plus the listed extra fields.

## 4. Preview route

`GET|HEAD <base>/preview/<token>/<path>`; `<base>` is `BasePath` (single project) or `BasePath/p/<slug>` (multi-project). No `requireAuth`; the token is the capability. Every failure (bad signature, expired, wrong `vid`/`pid`, out of scope, invisible, dot segment, `.zenbundle`, `__zen` other than the bridge or mounted shared vendor runtime, non-regular file) returns a bare `404`.

### 4.1 Token

`token = b64u(payloadJSON) + "." + b64u(HMAC-SHA256(key, b64u(payloadJSON)))`, unpadded base64url. Payload `{"v":1,"kind":"bundle|file","vid"|"pid":"...","scope":"<dir>","root"?: "project","exp":<unix seconds>}`; lifetime 12 h. Vault-plane tokens omit `root` (byte-compatible with v1); project-root tokens outside `.maxa/` set `"root":"project"` so tokens cannot cross between Vault and project planes. `vid` = first 32 hex of `sha256(real absolute Vault root path)` (single project; switching Vault invalidates tokens); `pid` = registry `project_id` (multi-project). Key: 32 random bytes per Vault/project, persisted with mode 0600 under `$XDG_STATE_HOME/maxa/zennotes/preview-keys/` (fallback `$HOME/.local/state/maxa/zennotes/preview-keys/`), outside every Vault, surviving restarts; `POST /api/session/rotate-token` regenerates keys and invalidates outstanding tokens across both planes.

Routing: single project registers the route in the inner router outside `requireAuth`. Multi-project recognizes `/preview/` in `serveProjectEntry` **before** the static-shell fallback, verifies signature and `pid` against the slug's registry entry using only the key, and returns 404 without opening the project Vault when invalid.

### 4.2 Serving

`<path>` is relative to the token scope, validated with the §1.3 lexical rules and opened like `extensionFile` (real path inside the real scope dir, regular file, `os.OpenRoot`). Served through `http.ServeContent` (HEAD; `Range` → 206; unsatisfiable → 416). Query `v`: when present and not equal to the file's live `sha16` → `409 {"code":"asset_version_mismatch"}`, checked before range handling. `__zen/bridge-v1.js` exactly at the scope root (bundle tokens only) and the read-only shared 3D/VFX runtime subsets under `__zen/vendor/{three@0.186,postprocessing@6.39,three.quarks@0.18,maxa-vfx@1}/` are served from `go:embed`.

Response headers (set with `Header().Set`, replacing global values):

```
Content-Security-Policy: sandbox allow-scripts allow-downloads; default-src 'none'; script-src P 'unsafe-inline' 'unsafe-eval' blob:; style-src P 'unsafe-inline'; img-src P data: blob:; media-src P blob:; connect-src P; font-src P data:; worker-src P blob:; frame-src 'none'; object-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors A
Access-Control-Allow-Origin: *
Access-Control-Expose-Headers: Content-Range, Accept-Ranges
Cache-Control: no-store
X-Content-Type-Options: nosniff
Referrer-Policy: no-referrer
Content-Type: <explicit, §4.3>
```

`P` = `<origin><base>/preview/<token>/` (trailing slash = path-prefix source); `A` = `<origin>`; `<origin>` is the server origin derived exactly like the same-origin decision in §3.3. No `Access-Control-Allow-Credentials`. The sandbox (no `allow-same-origin`) gives the page an opaque origin: it cannot read app cookies/storage or call authenticated APIs. `corsMiddleware` does not log `Origin: null` rejections for `/preview/` paths. Stage-1 browser Spike (Chromium 145, Firefox 146) passed with this exact policy: explicit path sources, sandbox, `fetch` + WebAudio decode of relative WAV, Range 206 and `?v=` 409. A future policy change MUST update this section and its vectors first.

### 4.3 MIME

`.html` `text/html; charset=utf-8`; `.js .mjs` `text/javascript; charset=utf-8`; `.css` `text/css; charset=utf-8`; `.json` `application/json`; `.txt` `text/plain; charset=utf-8`; `.md` `text/markdown; charset=utf-8`; `.wav` `audio/wav`; `.ogg .oga .opus` `audio/ogg`; `.mp3` `audio/mpeg`; `.flac` `audio/flac`; `.m4a` `audio/mp4`; `.png` `image/png`; `.jpg .jpeg` `image/jpeg`; `.gif` `image/gif`; `.webp` `image/webp`; `.avif` `image/avif`; `.svg` `image/svg+xml`; `.mp4` `video/mp4`; `.webm` `video/webm`; `.mov` `video/quicktime`; `.glb` `model/gltf-binary`; `.gltf` `model/gltf+json`; `.wasm` `application/wasm`; `.woff2` `font/woff2`; `.woff` `font/woff`; `.ttf` `font/ttf`; otherwise `application/octet-stream`.

## 5. Bundle index

Scanned once when the Vault opens (`status: loading` → `ready|error`), then updated incrementally on create/delete/rename of `zenbundle.json` or folders and on visibility-setting changes. `GET /api/bundles` remains scoped to the Vault watcher; full `<project_root>` discovery is owned by `@zenbundle`. An asset change invalidates only its bundle's cached hashes. `.zenbundle/`, `artifacts/bundles/`, and `tmp/zenbundle/` never trigger index, link-index or watcher work.

## 6. Bridge protocol v1 (`__zen/bridge-v1.js`)

Pages include `<script src="__zen/bridge-v1.js"></script>` (`../__zen/bridge-v1.js` from a subfolder; always relative to the bundle root). Without a host (file://, standalone) the script is absent or `ready` resolves `null`; pages MUST work without it.

Page API: `window.ZenBundle = {ready: Promise<Init|null>, focus(id), onFocus(cb), mark: {add(item, mark), update(item, mark), delete(item, markId)}, onMarks(cb), prefs: {get(key), set(key, value), delete(key)}}`; `mark.*`/`prefs.*` return Promises rejecting with `{code}`.

Handshake: the page posts `{"zb":"hello","v":1}` to `window.parent` with target `"*"`, retrying every 250 ms up to 1500 ms (then `ready` → `null`). The host accepts only when `event.source === iframe.contentWindow`, creates a `MessageChannel`, posts `{"zb":"port","v":1}` with target `"*"` transferring `port2`, and sends `init` over the port. Each iframe navigation closes the previous port and requires a new hello; a repeated hello in the same document replaces the port.

Port messages (structured-clone objects; unknown `t` ignored):

| Direction | Message |
| --- | --- |
| host→page | `{"t":"init","v":1,"bundle":{"manifest","title","items":[{"id","label","kind","review","sha16","url"}]},"focus":"<id>"\|null,"caps":{"mark":bool,"prefs":true},"prefs":{...}}`; `url` = `<root><asset>?v=<sha16>`; `caps.mark` = review capability and `review` section present. |
| page→host | `{"t":"focus","id"}`: host switches when the current item has no unsaved input, otherwise shows a banner offering the switch; unknown id ignored. |
| host→page | `{"t":"focus","id"}`: host selection changed; never moves keyboard focus into the iframe. |
| page→host | `{"t":"mark.add\|mark.update\|mark.delete","reqId":"<markId>","item","mark":{...}}`: host calls §3.6 with `by:"page"`; ≤ 10 requests per 10 s per session, else `rate_limited`. |
| host→page | `{"t":"mark.result","reqId","ok":true,"marksRev","marks"}` or `{"t":"mark.result","reqId","ok":false,"code"}` (`code` = §3.7 code, `rate_limited` or `unavailable`); the page library rejects with `timeout` after 5 s without a result. |
| host→page | `{"t":"marks","item","marksRev","marks"}` on any change of that item's drafts. |
| page→host | `{"t":"prefs.get\|prefs.set\|prefs.delete","reqId":"<uuid>","key","value"?}` → `{"t":"prefs.result","reqId","ok","value"?,"code"?}`. |

Prefs: the host stores them in `localStorage["zb:prefs:<vaultId>:<bundle dir>"]`, never in the Vault. Key `^[A-Za-z0-9_.-]{1,64}$` (`bad_key`), ≤ 32 keys per bundle (`quota_exceeded`), value JSON-serializable with UTF-8 JSON ≤ 4096 bytes (`too_large`).

## 7. Client obligations tied to the protocol

- Renewal: the host renews at most once per trigger (page becomes visible, < 10 min to `expiresAt`, manual reload); native players restore their position; custom pages get a visible "expired, click to reload" notice instead of a silent reload.
- Service workers MUST bypass `<base>/preview/`; preview URLs are never persisted in tab snapshots.
- A decision is submitted with the `expectedAssetHash` loaded with the item; a 409 keeps user input and explains `reason`.

## 8. Versioning

Any change to the field set, path rules, scope hash, store schema, error codes or bridge messages requires a new version (`zennotes.bundle/v2`, `bridge-v2.js`); v1 consumers reject unknown versions.
