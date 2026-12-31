# Nexus Dispatch — Formal Invariants & Counterexample Registry

This document catalogs the core system invariants of Nexus Dispatch (`nxd`), how each is enforced and tested by property-based tests, and the concrete counterexamples that were discovered and fixed.

## 1. Event Store & SQLite Projection (`internal/state`)

| Invariant | Enforcement / Proof | Test |
|---|---|---|
| **Append/List round-trip (including >64 KB payloads)** | `FileStore` uses an 8 MB `bufio.Scanner` ceiling and a stat-validated in-memory index cache synced on `Append` | `TestProperty_FileStore_FilterAndLimitEquivalence` |
| **Tail-order `Limit` & `Count` equivalence** | For every filter `f`, `List(f)` returns the last `min(Limit, len(all))` matching events in chronological order; `Count(f) == len(List(f))` | `TestProperty_FileStore_FilterAndLimitEquivalence` |
| **Incremental `Project` == `RebuildFrom`** | `RebuildFrom` truncates, replays all events, and sets `applied_event_count` in one atomic SQLite transaction; `projectStoryEscalated` derives deterministic IDs (`esc-<event_id>`); `projectReqSubmitted` and `projectStoryCreated` record `evt.Timestamp` | `TestProperty_SQLite_RebuildEqualsIncremental` |
| **Atomic `Project` & `RebuildFrom`** | Both execute inside SQLite transactions under `s.mu.Lock()`; cancellation or error rolls back cleanly | `TestProperty_SQLite_RebuildFrom_AtomicOnCancel` |
| **Non-clobbering branch projection** | `STORY_STARTED` uses `COALESCE(NULLIF(?, ''), branch)` so empty replays never erase a projected branch | `TestProperty_SQLite_RebuildEqualsIncremental` |

**Counterexamples fixed:**
- `RebuildFrom` previously ran `2N` autocommit transactions and released `s.mu` between truncate and replay (non-atomic on cancel + 100x+ slower).
- `projectStoryEscalated` generated a random ULID on every projection, breaking `RebuildFrom == Project` determinism.
- `projectReqSubmitted` / `projectStoryCreated` used wall-clock `CURRENT_TIMESTAMP` instead of `evt.Timestamp`.
- `BackfillAcceptanceCriteria`, `InsertAgent`, `ArchiveRequirement`, `ArchiveStoriesByReq` bypassed `s.mu.Lock()`.

## 2. Story Dependency DAG (`internal/graph`)

| Invariant | Enforcement / Proof | Test |
|---|---|---|
| **Topological & wave monotonicity** | For every edge `u -> v`, `pos[v] < pos[u]` in `TopologicalSort()` and `wave[v] < wave[u]` in `Waves()`; every node appears exactly once | `TestProperty_DAG_TopoWavesExportInvariants` |
| **Cycle soundness** | Any directed cycle causes both `TopologicalSort()` and `Waves()` to return an error | `TestProperty_DAG_CycleAlwaysRejected` |
| **Export determinism & edge uniqueness** | `AddEdge` registers both endpoints and deduplicates edges; `Export()` sorts `Nodes` and `Edges` | `TestProperty_DAG_TopoWavesExportInvariants` |
| **Defensive immutability** | `DependenciesOf` returns a fresh copy | `TestProperty_DAG_TopoWavesExportInvariants` |

**Counterexamples fixed:**
- Dangling edge endpoints caused false `"cycle detected"` errors on acyclic graphs.
- Duplicate `AddEdge` calls emitted duplicate edges in `Export()`.
- `Export()` iterated unsorted maps (non-deterministic JSON).
- `DependenciesOf` returned an aliased internal slice.

## 3. Path Confinement & Sanitization (`internal/sanitize`, `internal/criteria`, `internal/runtime`)

| Invariant | Enforcement / Proof | Test |
|---|---|---|
| **Identifier confinement** | Every `id` where `ValidIdentifier(id) == true` satisfies `SafeJoin(root, id)` strictly inside `root` (never `== root`, never `..`, never leading `-`) | `TestProperty_ValidIdentifier_AlwaysStrictlyInsideRoot` |
| **Root `"/"` handling** | `SafeJoin` normalizes trailing separator so `SafeJoin("/", "foo")` succeeds | `TestProperty_ValidIdentifier_AlwaysStrictlyInsideRoot` |
| **Valid UTF-8 & idempotent `Content`** | `Content` truncates on a UTF-8 rune boundary (`utf8.RuneStart`) | `TestProperty_Content_ValidUTF8BoundedIdempotent` |
| **Criteria symlink confinement** | `resolveWorkDirPath` follows `SafeJoin` with `EvalSymlinks` containment check | `TestProperty_FileCriteria_RejectSymlinkEscape` |
| **Command allowlist boundary & metachar rejection** | `IsCommandAllowed` rejects `;&|$<>\n\r\x00\` and requires word boundaries on non-space/slash prefixes | `TestProperty_IsCommandAllowed_RejectsMetacharsAndSuffixConfusion` |

**Counterexamples fixed:**
- **HIGH**: `ValidIdentifier(".")` and `ValidIdentifier("..")` returned `true`, and `SafeJoin(root, ".")` returned `root` itself.
- `SafeJoin("/", "foo")` failed due to `"//"` prefix check.
- `sanitize.Content` could slice mid-UTF-8 rune at byte 2000.
- `criteria.IsCommandAllowed("pytest_evil")` returned `true` (missing word boundary).
- `file_exists` / `file_contains` followed symlinks outside `workDir`.

## 4. Criteria Formatting (`internal/criteria/format.go`)

| Invariant | Enforcement / Proof | Test |
|---|---|---|
| **Token preservation** | ASCII markers (`-`, `*`, `1.`, `2)`) require trailing whitespace; leading punctuation is stripped before abbreviation lookup | `TestProperty_Format_PreservesTokensAndMatchesMarkdown` |
| **Markdown consistency** | `FormatMarkdown` has exact line count `== len(Format)` | `TestProperty_Format_PreservesTokensAndMatchesMarkdown` |

**Counterexamples fixed:**
- `Format("3.14 is returned")` returned `["14 is returned"]`; `Format("-v flag")` returned `["v flag"]`; `Format("*User")` returned `["User"]`.
- `Format("Supports (e.g. JSON).")` split after `(e.g.`.

## 5. Bayesian Routing (`internal/routing/bayesian.go`)

| Invariant | Enforcement / Proof | Test |
|---|---|---|
| **Probability/Variance/Confidence bounds & monotonicity** | `SuccessProbability ∈ [0,1]`, `Variance ≥ 0`, `Confidence ∈ [0,1]`; `OutcomeSuccess` non-decreasing, `OutcomeFailure` non-increasing | `TestProperty_BayesianPrior_BoundsMonotonicityAndDecay` |
| **Persistence validation** | `Load` rejects negative, `NaN`, or `Inf` `Alpha`/`Beta` | `TestProperty_BayesianPrior_BoundsMonotonicityAndDecay` |
| **Race-free `InitDefaults`** | Single write-lock check inside `initDefaultPriors` eliminates TOCTOU clobber | `TestProperty_BayesianRouter_ConcurrentInitDefaults` |

## 6. LLM Error Classification (`internal/llm/errors.go`)

| Invariant | Enforcement / Proof | Test |
|---|---|---|
| **Fatal vs. Capacity disjointness** | `IsCapacityError` returns `false` whenever `IsFatalAPIError(err)` is `true` or status is `404` | `TestProperty_ErrorClassification_DisjointInvariants` |
| **Quota 429 recognition** | `IsCapacityError` returns `true` for `*QuotaError{StatusCode: 429}` | `TestProperty_ErrorClassification_DisjointInvariants` |

**Counterexamples fixed:**
- `&APIError{StatusCode: 403, Message: "rate limit abuse"}` previously returned `true` for BOTH `IsFatalAPIError` and `IsCapacityError`.
- `&APIError{StatusCode: 404, Message: "model 'overloaded' not found"}` previously returned `IsCapacityError == true`.
- `&QuotaError{StatusCode: 429}` previously returned `IsCapacityError == false`.

## 7. Security Knowledge Base & Scanners (`internal/security`)

| Invariant | Enforcement / Proof | Test |
|---|---|---|
| **Severity total order & round-trip** | `Info < Low < Medium < High < Critical`; `ParseSeverity(s.String()) == s` | `TestProperty_Severity_TotalOrderAndRoundTrip` |
| **Deep immutability & idempotence** | `KnowledgeBase.Add` deep-copies `Languages`, rejects empty IDs, and is a no-op on duplicates | `TestProperty_KnowledgeBase_AddImmutabilityAndIdempotence` |
| **JSON array extraction & `relPath`** | `extractJSONArray` validates candidates via `json.Valid`; `relPath` checks `rel == ".." || HasPrefix(rel, ".."+sep)` | `TestProperty_Scanners_ExtractJSONArrayAndRelPath` |

## 8. Engine Cost, Budget, Splits & Timeline (`internal/engine`)

| Invariant | Enforcement / Proof | Test |
|---|---|---|
| **Deterministic, non-negative, linear LLM cost** | `CalculateLLMCost` picks the lexicographically first model key and clamps negative inputs | `TestProperty_CalculateLLMCost_DeterministicNonNegativeLinear` |
| **Budget isolation, monotonicity & fail-closed** | `BudgetGuard.Check(reqID)` isolates spend per requirement, tails `metrics.jsonl` incrementally, and sets `Undetermined=true` on read errors | `TestProperty_BudgetGuard_IsolationMonotonicityAndFailClosed` |
| **Split soundness** | `ValidateSplit` requires `>= 2` children, valid IDs, unique suffixes, disjoint owned files, and bounded depth/complexity | `TestProperty_ValidateSplit_RejectsInvalidSplits` |
| **Chronological timeline** | `BuildTimeline` sorts `Entries` ascending by timestamp, with `Merged <= Total` and `Duration >= 0` | `TestProperty_BuildTimeline_ChronologicalAndBounded` |
