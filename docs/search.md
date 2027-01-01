---
type: Guide
title: Review History Search
description: Search completed reviews by keyword, meaning, repository, branch, time, verdict, and state.
generated: {by: human:rodboev, at: '2026-12-30T11:56:57Z'}
---

Roborev can search completed review history across every repository in the local
review database. Search is available through the CLI, the daemon HTTP API, and
the read-only MCP server.

Keyword search (called **lexical** search in the CLI) works without setup or a
network request. **Semantic** search finds reviews by meaning, and **hybrid**
search combines both methods. These optional modes use an embedding provider,
which converts text into numbers for comparison, through an OpenAI-compatible
endpoint.

## Search from the CLI

```bash
roborev job search "retry provider failures" --agent
roborev job search retry provider failures
roborev job search "database is locked" --lexical
roborev job search "concurrency problems during shutdown" --semantic
roborev job search "stale cache" --repo roborev --branch main --open
roborev job search "authentication" --since 720h --verdict fail --limit 10
roborev job search "deadlock" --json
```

Search is global by default. Roborev does not infer a repository from the
current directory. Use `--repo` with a registered repository path, name, or
identity when you want a narrower scope. An identity searches all checkouts of
that repository. A name works the same way unless it refers to different
repositories, in which case search lists the matching paths. Pass a checkout
path to search just that checkout.

The available filters are:

| Filter | Meaning |
|--------|---------|
| `--repo <path-or-name>` | One registered repository |
| `--branch <name>` | Exact branch name |
| `--since <value>` | Positive Go duration such as `72h`, or an RFC3339 timestamp |
| `--verdict pass\|fail` | Parsed review verdict |
| `--open` | Open reviews only |
| `--closed` | Closed reviews only |
| `--limit <n>` | At most 1 to 100 grouped results; default 20 |

Open and closed reviews are both searched when neither state flag is present.
The mode flags `--lexical`, `--hybrid`, and `--semantic` are mutually exclusive.
With no mode flag, the CLI requests `auto` mode. Quoted and unquoted query words
behave the same: `roborev job search retry failures` and
`roborev job search "retry failures"` search for the same text.

Use `--agent` for concise agent-readable output: an `OK search` header reports
the count, query, effective mode, and coverage warnings, followed by one
`- key=value` row per result. Values containing whitespace are quoted and
escaped. The flag changes formatting only; it does not select a search mode. Use
`--json` for the complete response. These two output flags are mutually
exclusive.

Search results identify the exact job and review that matched. Use
`roborev job show <job-id>` to read the full review and its responses.

## Search modes

| Mode | Behavior |
|------|----------|
| `auto` | Uses hybrid search when embeddings are configured and ready, or ordinary lexical search when embeddings are not configured. A temporarily unavailable semantic path falls back to lexical with a degradation reason. |
| `lexical` | Uses local SQLite full-text search only. It never calls the embedding provider. |
| `hybrid` | Requires lexical and semantic search, then combines their ranked results. |
| `semantic` | Requires the embedding provider and a ready vector generation. |

Explicit `hybrid` and `semantic` requests fail when their semantic leg is not
available. An unconfigured provider is a bad request; a configured provider or
vector index that is temporarily unavailable is a service-unavailable error.
`auto` remains usable and reports its effective mode as `lexical` instead.

Lexical input is treated as literal text rather than raw FTS5 syntax. Roborev
also searches local identifiers such as repository, branch, ref, job UUID,
review UUID, review type, agent, and full commit SHA. Identifier matches rank
ahead of ordinary text matches. A hexadecimal query from 7 through 40 characters
also matches commit SHA prefixes case-insensitively. An ambiguous prefix can
return more than one result within the requested limit.

A short SHA also matches either end of a reviewed range.

Lexical search ignores case and most accents: `muller` finds `Müller`, and
`Müller` finds `Muller`. In languages that put spaces between words, it matches
whole words, so `mull` does not find `Müller`.

Lexical search finds words in scripts written without spaces, such as Chinese
and Japanese, inside longer text. For example, `検索` finds a review containing
`全文検索機能`. When a query contains any such word, its other words, including
English ones, are also found inside longer text: `API 超时` finds a review
containing `调用API超时`. Lexical results for these queries are listed newest first,
after exact identifier matches.

### Panel results

A multi-agent panel appears once in a result page, even when several panel
members matched. Roborev groups panel members and synthesis reviews by panel
run, combines the best lexical and semantic matches for that group, and returns
the job ID, metadata, and excerpt of the member selected by ranking.

Filters apply to each matching member before grouping. For example, an open
panel member can satisfy `--open` even when the panel synthesis review is
closed. The returned job ID still identifies the matching member. Running
`roborev job show --json` on that member returns its synthesis parent in
`panel.synthesis_job_id`, and the MCP review detail returns it in
`synthesis_job_id`. Comment on and close the parent, not the member.

## Coverage and result state

Human-readable output and JSON responses report the effective mode and current
index coverage. Three flags describe different conditions:

| Field | Meaning |
|-------|---------|
| `degraded` | `auto` could not use the complete semantic path and returned the available lexical or bounded hybrid result. `degraded_reason` explains why. |
| `partial` | The initial canonical mirror is incomplete, a vector generation needed by the effective mode is incomplete, or semantic retrieval reached its candidate ceiling. Some eligible history may not be represented. |
| `bounded` | Semantic retrieval exhausted its fixed candidate ceiling before it could prove the requested page complete. `bounded_reason` is `semantic candidate ceiling exhausted`. |

`partial` describes coverage, while `degraded` describes how the requested mode
ran. They can be set independently. Explicit semantic and hybrid searches return
a service-unavailable error when the candidate ceiling prevents a complete page.
In `auto` mode, Roborev returns the reachable result, sets all applicable
fields, and keeps the limit bounded.

The `coverage` object reports whether the canonical mirror scan is complete, its
known backlog, whether embeddings are configured, vector state, embedding
backlog, and skipped documents. Vector state is one of `disabled`, `building`,
`active`, `replacing`, or `unavailable`. Mirror backlog is omitted while its
exact size is not yet known.

## Freshness and backfill

The daemon scans existing reviews at startup. Every five minutes, it refreshes
only jobs recorded in the local search change log. Completing, closing,
reopening, commenting on, or rerunning a job refreshes only that job's search
document. Repeated updates to the same job coalesce. Embedding backfill
continues without rereading unchanged review history between batches. Pulls from
PostgreSQL sync refresh only the changed reviews right away.

Changes that span multiple jobs, such as commit-level comments, repository
remaps, and repository merges, refresh the jobs recorded in that log right away,
without a full scan. The periodic sweep also picks up missed events. Job updates
do not postpone that sweep. Synced reviews can import vectors from another
machine; see
[Shared vectors across synced machines](#shared-vectors-across-synced-machines).

Lexical rows become available as mirror pages commit. A first embedding
generation is not activated until all current documents have been handled.
During this initial backfill, `auto` uses lexical search and the health and
coverage fields report progress.

Changing the model, dimensions, `request_dimensions`, endpoint, input type mode,
a role prefix or suffix, content recipe, or `fingerprint_salt` starts a
replacement generation. Upgrading Roborev with the same settings keeps serving
and filling the existing generation, so an upgrade does not re-embed stored
reviews. Roborev keeps the old generation on disk during the build but does not
query vectors from an incompatible generation. `auto` therefore degrades to
lexical search until the replacement activates. Explicit semantic and hybrid
requests remain unavailable during that window.

Search ranks and filters reviews in the sidecar, then loads the returned page
from the canonical review database. Closing, reopening, commenting on,
remapping, or rerunning a review wakes reconciliation, so the sidecar follows
those changes within seconds. If a returned review no longer exists or no longer
matches the filters, Roborev shows another member of its panel instead, or drops
the hit, and wakes reconciliation.

Use `roborev daemon status` to watch search health. The Search section reports
indexed lexical documents, mirror state and backlog, vector state, embedded and
pending counts, skipped documents, rate, ETA, credential availability, and the
latest sanitized provider error when available. The same data is available in
the `search` object from `GET /api/health`.

## Shared vectors across synced machines

When a daemon has both `[search.embeddings]` and `[sync]` enabled, it shares
review-search vectors with the other daemons on the same PostgreSQL database.
There is no setting.

- Before embedding a review, the daemon looks up the review's UUID and the
    SHA-256 of the exact text it would embed in PostgreSQL. On a match it
    imports the vectors and makes no provider call.
- After embedding a review, the daemon publishes its vectors. A daemon only
    publishes vectors for a review that sync has already stored in PostgreSQL. A
    review embedded before sync pushes it is published right after the push.
    Pushes publish only the pushed reviews' vectors.
- Startup and full rescans publish existing local vectors. Sync pulls and sweeps
    publish vectors for changed reviews. Matching shared entries are skipped.
- Only daemons with the same `base_url`, `model`, `dims`, `request_dimensions`,
    `input_type_mode`, role prefixes and suffixes, `fingerprint_salt`, and
    document recipe share vectors. Other daemons embed for themselves.
- Sharing is best effort. If PostgreSQL is unreachable, a stored vector is
    unusable, or the review text differs between machines, the daemon embeds the
    review itself. Search queries never contact PostgreSQL.

Vectors are stored in the `review_search_vectors` table. Deleting a review from
PostgreSQL deletes its vectors. A database role without `CREATE` privilege keeps
syncing without shared vectors.

## Configure Voyage embeddings

Embeddings are configured only in the global `~/.roborev/config.toml`.
Repository configuration cannot select or redirect an embedding provider.

Export the API key into the daemon's environment, then add this configuration:

```bash
export VOYAGE_API_KEY="..."
```

```toml
[search.embeddings]
base_url = "https://api.voyageai.com/v1"
model = "voyage-4-large"
dims = 1024
api_key = { env = "VOYAGE_API_KEY" }
input_type_mode = "retrieval"
batch_size = 32
timeout_seconds = 30
```

Restart the daemon after changing embedding settings. In retrieval mode, Roborev
sends `input_type = "document"` while indexing and `input_type = "query"` while
searching.

This release supports Voyage's default 1,024-dimensional output for
`voyage-4-large`. Roborev validates the configured dimension but does not send
Voyage's provider-specific `output_dimension` parameter. Non-default Voyage
dimensions are outside this release.

## Configure EmbeddingGemma 2 text embeddings

An operator can configure a local OpenAI-compatible server for optional text
search. Roborev sends review text and queries; it does not load model weights or
encode images, audio, or video. Existing embedding settings and defaults remain
unchanged.

The
[EmbeddingGemma 2 model card](https://ai.google.dev/gemma/docs/embeddinggemma/model_card_2)
describes native 768-dimensional output. This recipe targets
[`google/embeddinggemma-2` at revision `914f7f89142e33e77833254d9c9b90c3cef7303b`](https://huggingface.co/google/embeddinggemma-2/tree/914f7f89142e33e77833254d9c9b90c3cef7303b).
Use an endpoint whose operator binds a serving alias to that checkpoint,
tokenizer, pooling, precision, and output width. For example:

```toml
[search.embeddings]
base_url = "http://127.0.0.1:8080/v1"
model = "embeddinggemma-2-text-914f7f8-f32-mean-768-v1"
dims = 768
input_type_mode = "none"
document_prefix = "title: none | text: "
query_prefix = "task: search result | query: "
batch_size = 4
```

The alias is an operator convention, not proof that HTTP has verified the
checkpoint or serving settings. Change the alias or existing `fingerprint_salt`
when weights, tokenizer, pooling, precision, quantization, or other settings
change the vectors. Restart the daemon after changing embedding configuration.
Changing a prefix or suffix starts a replacement generation; prefixed inputs
cannot reuse vectors stored by releases without prefix support.

Keep the trailing spaces in both prefixes. Roborev adds each prefix once to
plain review chunks or queries. Configure the server to accept already prompted
text and **not add the prompts again**. `input_type_mode = "none"` omits
`input_type`; the role is expressed by the literal text prefix.

The server recipe must use mean pooling with prompt tokens included and return
L2-normalized vectors. Use bfloat16 or float32 activations; float16 can overflow
and produce invalid or degraded results. Roborev retains its existing client L2
normalization and rejects wrong widths, zero norms, and nonfinite values. That
validation does not certify model identity or inference quality.

The server must admit the full formatted text within the shared 8,192-token
input window, including prefixes, without silently dropping text. Roborev's
rune-based chunks do not count model tokens. `model_context_tokens` and
`max_batch_tokens` pack batches using an operator-supplied conservative bound;
they do not tokenize or enforce per-input admission.

`batch_size = 4` is a CPU starting point, not a tested performance guarantee.
Two deadlines apply:

- Indexing: a normal background pass stops after **30 seconds** and keeps the
    reviews it finished. If the pass reaches that deadline without finishing a
    review, the next pass retries the interrupted review alone without the
    30-second limit. Each embedding request must still finish within
    `timeout_seconds`. A request that takes longer fails as a provider error on
    every attempt, so the replacement generation never activates and `auto`
    stays on lexical search. Lower `batch_size` until one batch finishes well
    within `timeout_seconds`.
- Search queries: each query embedding must return within **three seconds**, and
    raising `timeout_seconds` does not extend it. A slow query makes explicit
    semantic and hybrid search unavailable, and `auto` falls back to lexical
    results.

Choose a deployment that meets both budgets.

Leave `request_dimensions` unset: Roborev then sends no `dimensions` request
parameter, and it never slices returned vectors. Changing `dims` only changes
the expected response width. Reduced 512/256/128-dimensional output requires a
separately configured serving recipe that truncates and L2-normalizes again
before returning vectors. Use native 768 unless the endpoint explicitly supports
that transform for both roles.

The native width and recipe are source-verified, and Roborev's HTTP transport is
covered with synthetic servers. Actual serving, automatic prompt handling,
tokenizer admission, inference, and retrieval quality have not been tested.

## Embedding credentials

Configure credentials under `[search.embeddings]` in `~/.roborev/config.toml`.
Starting with 0.70.0, replace `api_key_env = "NAME"` with
`api_key = { env = "NAME" }`.

`api_key` is the key itself as a string, or a table naming its source:
`{ env = "NAME" }` for an environment variable or `{ file = "PATH" }` for a key
file. A daemon started by a service or autostart may not inherit your shell's
environment. For those setups, a private key file avoids relying on an exported
variable:

```toml
api_key = { file = "~/.config/roborev/embedding.key" }
```

The daemon reads the file at startup, expands `~/`, and removes trailing newline
characters. The file must be a regular file you own with mode `0600`. On macOS
and Linux the path may be a symlink if the file it points to meets the same rule
and other users can't change any folder on the way; Windows refuses a symlinked
key file. Missing, empty, unreadable, or insecure key files disable semantic
search; restart after changing the file or environment.

If a configured key source is missing or cannot be read, the daemon starts
normally and keeps reviews and keyword search running. It makes no embedding
requests and emits no startup warning. `auto` search falls back to lexical
results with `Degraded: no embedding API key` and a source-specific reason.
Explicit semantic and hybrid modes return that reason as a service-unavailable
error.

For a local embedding server that needs no authentication, leave `api_key`
unset. Roborev then sends embedding requests without an authorization header.
This differs from configuring a key source whose value is missing. Restart the
daemon after changing embedding settings or credentials.

Health reports `credential` as `missing`, `rejected`, or `ok`, plus
`credential_source` (`inline`, `env:NAME`, or `file:<configured path>`) and
`credential_reason` when unavailable. These fields never contain the key. `ok`
does not prove that the provider has accepted a request. A 401 or 403 sets
`rejected`, and search explains, for example,
`embedding authentication rejected (401)`. A successful embedding request clears
the rejection; lexical scans and existing vectors do not.

Plain HTTP is accepted only for loopback endpoints by default. Set
`trust_private_network = true` only for an HTTP service on a private network
whose transport boundary you trust. HTTPS endpoints need no override.

## Privacy boundary

Enabling hosted embeddings sends the rendered review documents to the configured
provider. Those documents include commit subjects, review type and verdict,
structured summaries, findings, suggested fixes, legacy review output, and human
responses.

Raw prompts, diffs, patches, command lines, job logs, token data, repository
paths, remote identities, and outputs from ineligible job types are excluded
from embedding input. Repository names, branches, refs, UUIDs, agent names, and
commit SHAs are indexed locally as lexical identifiers and are not added to
embedding input by that identifier index.

The included review and response fields are free-form prose. They can themselves
quote code, paths, URLs, logs, or other sensitive text. Roborev does not redact
those quotations before sending them to the provider. Review the provider's
retention and privacy terms before enabling hosted embeddings.

With sync enabled, vectors of synced reviews are also stored in PostgreSQL. They
are derived from review text that sync already stores there.

Lexical-only operation keeps search local and makes no embedding network call.

## Storage and recovery

Search data is derived local state in `reviews.search.db`, next to the canonical
`reviews.db`. It contains the text mirror, FTS index, and local vector
generations. It is not synchronized to PostgreSQL and is never the source of
truth for review content or liveness. Synced daemons share vectors separately;
see
[Shared vectors across synced machines](#shared-vectors-across-synced-machines).

The daemon checks the search database in the background at startup. Searches
wait for the check. If the database can't open, reviews continue while the
daemon retries. Run `roborev daemon status` to see the error category. Check the
daemon log for the cause.

On a schema mismatch or structural corruption, the daemon removes and rebuilds
the search sidecar and its SQLite journal files. The canonical `reviews.db` is
not removed or rewritten by this recovery. Missing FTS5 or vector runtime
support is reported as a binary capability error because rebuilding cannot fix
it.

## HTTP and MCP

The daemon exposes read-only search at `GET /api/search` on its existing local
API boundary:

```bash
curl --get http://127.0.0.1:7373/api/search \
  --data-urlencode 'q=retry provider failures' \
  --data-urlencode 'mode=auto' \
  --data-urlencode 'state=open' \
  --data-urlencode 'limit=20'
```

Query parameters are `q`, `mode`, `repo`, `branch`, `since`, `verdict`, `state`,
and `limit`. The response includes query and mode state, coverage, and grouped
hits with canonical job and review IDs, repository/ref metadata, score, matching
legs, and a bounded excerpt. Interpret `score` together with `mode`; lexical,
semantic, and hybrid modes use different ranking scales.

An unfiltered, empty multi-word lexical search with complete coverage includes
an `every_word_required` hint: “no review contains every word; search again with
fewer words”. Human and agent output write `Hint: <message>` to stderr. JSON and
MCP include `hints` with `code` and `message`. Punctuation-only fields do not
count as searchable words. Single-word misses, incomplete coverage, and semantic
or hybrid searches omit the hint.

The MCP tool `roborev_search_reviews` accepts the same inputs and returns the
same response fields. Use `auto` for ordinary discovery, `lexical` for exact
paths, identifiers, or quoted errors, and `semantic` when wording-independent
retrieval is specifically needed. Then call `roborev_get_review` with the
returned `job_id` and fetch responses only when needed.

Missing or rejected embedding credentials produce an `unavailable` MCP error
with `no embedding API key` or `embedding authentication rejected (401/403)`.
MCP errors omit credential-source details and unrecognized provider messages.
