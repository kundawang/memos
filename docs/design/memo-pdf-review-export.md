# Filtered PDF Review Export Design

Status: Unreleased

Date: 2026-12-03

Related: [Memos Export Format](memos-export-format.md) for the full archive this complements,
[Multi-Spaces](multi-spaces.md) for the SPACE audience and membership rules this export reuses,
[API Abuse Controls](api-abuse-controls.md) for the shared export rate limit.

## Summary

An editor sometimes needs to hand a reviewer a slice of the notes: the memos from one period, carrying one tag, without giving
the reviewer an account. The existing export only produces the creator's complete archive, including every attachment, comment,
and archived memo, and is restricted to instance administrators.

This design adds a second, independent export: a PDF review document the signed-in user generates from the memos they can
currently read, narrowed by time range, tag, and the same CEL filter language `ListMemos` accepts. Each memo is rendered as
plain text — title, body, creation time, and an absolute source link — in a stable time-then-ID order, so two memos sharing a
timestamp still have a deterministic page position.

The full archive export is unchanged. Nothing in the archive route, its ZIP format, or its administrator-only authorization is
modified.

## HTTP surface

`GET /file/me/memos/export.pdf`, authenticated with the same refresh-token cookie or bearer token as the other `/file` routes,
serves `application/pdf` as an attachment named `memos-review-<username>-<YYYYMMDDTHHMMSSZ>.pdf`. `HEAD` runs every check and
returns the headers alone, mirroring the archive preflight.

Query parameters, all optional:

| Parameter | Meaning | Accepted form |
| --- | --- | --- |
| `tag` | Keep memos carrying this exact tag. | Any tag string; rendered as a `tag in ["…"]` CEL term. |
| `from` | Only memos created at or after this instant. | RFC 3339 timestamp or bare `YYYY-MM-DD` (midnight UTC). |
| `to` | Only memos created at or before this instant. | RFC 3339 timestamp; a bare date expands to that day's `23:59:59`. |
| `filter` | An arbitrary memo CEL expression, AND-combined with the other terms. | Anything `ListMemos` accepts. |

A malformed date or reversed range answers `400 Bad Request` before any data is read; a CEL expression that fails to compile or
render also answers `400`. The response is never a silently empty document for bad input — an empty document is produced only
when the filters are valid but match nothing, and it carries an explicit "No memos matched" page.

## Access scope and cross-Space changes

The export does not invent an authorization path. It resolves the caller the same way `ListMemos` does and passes the same
`store.MemoAccessScope` predicate to the store, so the database excludes rows the caller cannot read:

- another user's `PRIVATE` memos,
- `PROTECTED` memos for an anonymous caller (the route requires a signed-in user regardless),
- `SPACE`-audience memos in Spaces the caller does not actively belong to.

Because the predicate is re-evaluated on every request, removing a reviewer's Space membership removes that Space's memos from
the next export without any cache or stale snapshot to invalidate. A CEL filter naming a Space goes through the same
space-membership validation as `ListMemos`, so membership cannot be probed through the export endpoint. Archived memos follow
the collection rule and stay out.

## Bounded reads and failure behavior

Two bounds keep the work finite:

- `MaxExportMemos` (2000) is applied as a query `LIMIT`; matching more rows sets a truncation flag and logs a warning rather
  than growing the document without bound.
- `MaxContentBytes` (100 KiB) truncates any single memo's body on a rune boundary with a `…[truncated]` marker.

All matching rows are loaded and the whole PDF is rendered into an in-memory buffer before the first byte reaches the HTTP
response writer. A read or render failure therefore returns a JSON error response with no PDF headers committed and no partial
file delivered; the `commitOnWrite` wrapper used by the archive records whether any byte escaped, in which case the failure is
logged instead of masked.

Concurrency and rate limiting reuse the archive machinery: the export consumes one unit of the per-user `archive_user` budget
(10/hour by default), and a dedicated weighted semaphore allows two concurrent PDF renders.

## PDF rendering

The renderer lives in `internal/memopdf` and writes minimal PDF 1.4 with no third-party dependency and no embedded font file.
It uses the predefined `STSong-Light` Type0 font with the `UniGB-UTF16-H` character map and the Adobe-GB1 character collection,
which every conforming PDF viewer ships. Text is encoded as UTF-16-BE, so Chinese and Latin text share one composite font and
round-trip through text extraction.

Layout is intentionally plain: an A4 page, fixed margins, three text styles (document/memo titles, body, metadata line), CJK
line breaking between any glyphs and Latin breaking at word boundaries, and an invisible link annotation on each memo's source
URL pointing at `<instance URL>/memos/<uid>`.

## Layering

- `internal/memopdf` — transport-free PDF encoding, text wrapping, and link annotations; knows nothing about memos.
- `core/memopdfexport` — request parsing and validation, the `FindMemo` translation, bounded read, stable ordering, and document
  assembly.
- `server/api` — one method on `APIService` that resolves the caller, validates the CEL filter through the existing helper, and
  runs the core exporter.
- `server/fileserver` — the HTTP route, authentication, rate limit, semaphore, headers, and status-code mapping.

## Decisions

- **No new dependency.** A hand-written PDF writer using a predefined CJK character collection avoids both a heavy PDF library
  and shipping a font asset, while keeping the output verifiable by standard PDF parsers.
- **Filters reuse the CEL engine instead of bespoke query parameters.** Tag and time are translated into the same engine
  `ListMemos` uses, so behavior stays identical to the feed and every future filterable field works through `filter` for free.
- **Plain text rather than rendered Markdown.** An offline reviewer needs the words, timestamps, and a link back; a deterministic
  text layout keeps pagination and extraction stable and avoids bundling a Markdown renderer's output semantics into a PDF.
- **Authenticated self-scope, not an administrator tool.** The archive remains the administrator-only full account export; the
  PDF is a personal, access-scoped review document and never exposes memos the caller could not already read.
