# Go Documentation and Comment Standards

Every code comment must be self-contained: a reader with only the code in front of them understands the contract without opening another document.

## 1. Summary First, Plain English

Every package doc and exported type or function opens with 1–2 direct sentences starting with the symbol name (standard `godoc` style).
Lead with what the code does or enforces right now, not backstory or history.

## 2. ASCII Diagrams for Flow, Pipelines, State Machines, and Locking

Use indented `godoc` preformatted blocks (4 spaces after `//`, plain ASCII `->`, `+--`, `|--`, `|`, `-`) whenever explaining a request pipeline, failover state machine, lock hierarchy, or concurrency sequence.
Keep every diagram content line at most 68 columns so rendered `pkg.go.dev` and IDE hover views never soft-wrap.

```go
// Proxy forwards Cloud Code and AICode traffic with reactive failover.
//
//     agy request
//       -> buffer body (<= 64 MiB)
//       -> router.Select(cascadeID, group)
//       -> attach Bearer token (5m refresh margin)
//       -> upstream POST
//            |-- 200 OK (peek first SSE data line) -> stream & flush
//            |-- 429 / RESOURCE_EXHAUSTED -> lookup reset -> remap IDs -> retry
//            |-- 401 -> force refresh -> retry once
//            +-- 403 TOS_VIOLATION -> quarantine suspended -> fail loud
```

## 3. Concise Decision Lists for Branching Rules

Go doc comments render plain text and bullet lists (`// - ...`), not HTML tables.
Express branching matrices as short, scannable bullet lists (`condition -> outcome`) instead of multi-paragraph prose or wide ASCII `---+---` tables.

## 4. Structured Contract Labels

On non-trivial methods, place short labeled lines right below the summary when applicable:

- `Locking:` mutex order or concurrency guarantee.
- `Preconditions:` caller invariants required before calling.
- `Guarantees:` atomicity, persistence, or idempotency guarantees.

## 5. Coordinator-Level Overview, Not Repeated Helper Essays

Place the component architecture diagram once on the coordinator type (or package doc).
Private helpers document only local, non-obvious invariants instead of repeating the surrounding type's architecture.

## 6. Numbered Step Landmarks in Orchestrating Methods

In multi-step orchestrating methods (~25+ lines with distinct phases), place brief `// 1. ...`, `// 2. ...`, `// 3. ...` phase markers in the function body so readers can trace execution order directly in the code.

## 7. Concrete Input -> Output Examples for Transforms and Parsers

For parsers, classifiers, and normalizers, show 1–3 concrete examples instead of prose edge-case paragraphs:

```go
// ClassifyModel maps a Cloud Code model name to its quota group.
//
// Examples: "claude-opus-5-5" -> Group3P, "gpt-5" -> Group3P, "gemini-4-neon" -> GroupGemini.
```

## 8. Proportional Length and Explicit Bans

| Code complexity | Target comment size |
| --- | --- |
| Self-evident getters, trivial structs, 1-line pass-throughs | 0–2 lines (remove noise rather than padding) |
| Small helpers with one non-obvious invariant | 1–5 lines (plus 1-line `Examples:` if transform) |
| Complex coordinators (proxy, router, token manager, store) | Concise summary + <= 68-col ASCII diagram + contract labels or short bullets |

Explicitly banned across all Go comments:

- **Spec/task locators:** never reference plans, tasks, or review checklists (such as `Task 3`, `Review Focus #4`, `spec §2`) — state the rule itself.
- **Refactor and git history:** do not narrate history (*"split out of..."*, *"added in..."*); describe the code as it is now.
- **Debugging diaries and deleted-code postmortems:** no pasted test output or notes about removed approaches.
- **ALL-CAPS emphasis on ordinary words:** never use `BEFORE`, `ONLY`, `WOULD`, `INSIDE`, `NOT`, `MORE`, `TWO`, `DIFFERENT`, `FIRST`, `RAW`, or `WHICH` for emphasis (real acronyms like `HTTP`, `SSE`, `UUID`, `OAUTH`, `JSON`, `TTL` remain uppercase).
- **Stale symbol references:** never name parameters, fields, or functions that no longer exist.
