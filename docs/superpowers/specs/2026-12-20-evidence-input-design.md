# Bounded evidence for one-shot agents

## Problem

One-shot agents accept positional prompts. Operators with a separate semantic ranker need a bounded way to combine its candidates with exact words without exposing documents as command arguments.

## Design

Example `{"question":"alpha","chunks":["alpha","beta"],"semantic":[1],"keep":1}`. Require question and chunks. Use standard Go JSON replacement semantics for escaped unpaired surrogates. Reject duplicate, case-variant, unknown and null fields and null entries. Reject --select with --evidence-stdin before startup. Use k1=1.2, b=0.75 and IDF log((N+1)/(df+0.5)), so the example retains index 0. Count each query word occurrence. For the query "alpha alpha beta" over ["beta","alpha"] with keep=1, retain index 1. With no match prefer semantic order. Do not prompt for interactive model selection after consuming stdin.

Add one opt-in to `axis agent -p`. Reject use outside print mode or with resume or desk leases before cluster work. Keep existing defaults, permissions and JSON error handling.

* `--evidence-stdin` replaces all positional arguments with one strict UTF-8 JSON object up to 262144 bytes. Require a nonblank question (up to 900 runes), 0 to 128 nonblank chunks (each up to 1250 runes), optional unique in-range zero-based semantic indices and keep (1 to 8, default 3). Reject unknown fields, invalid counts and trailing input. Zero chunks sends the question alone. Prefer the highest positive lexical BM25 match (case folded words with internal hyphens), then supplied candidates, filling remaining slots in lexical order. Round final scores to nine decimal places before sorting. Keep input order for ties, including mathematically equivalent terms subject to floating-point rounding. Keep source order and indices in the rendered JSON. Include clear untrusted-data and incomplete-evidence instructions. Reject a rendered prompt over 12288 bytes. Unselected chunks stay out of the conversation. The normal daily session log can contain selected material. No automatic network calls for ranking.

## Non-goals

No changes to tool output budgets, file or schema pagination, compaction or saved history. No routing changes, subprocesses, new persistent state, execution authority or separate sharing service inside AXIS. Selected chunks follow normal inference routing, including remote backends, as flag help must state.

## Alternatives
Wrapping positional prompts leaks arguments to process listings. The evidence selector is for focused questions. Exhaustive tasks need the original data. Prompt text is advisory and cannot provide isolation.

## Research

[BM25](https://nlp.stanford.edu/IR-book/html/htmledition/okapi-bm25-a-non-binary-model-1.html) and [rank fusion](https://doi.org/10.1145/1571941.1572114) motivate using lexical and semantic ranks without comparing scores. In two synthetic 24-record corpora the top three covered all required records on 16/24 questions with lexical search, 23/24 with embeddings and 24/24 by keeping one lexical result then filling from semantic ranks. This measures retrieval only. Compare coverage and rendered bytes in fixtures. No general speed claim.

## Tests

Test a recording remote backend, lexical ties and zero-match behavior, plus explicit picker conflicts before startup. Replay the corpus in cmd/axis/testdata/evidence.json.

Exercise lexical and merged ordering, ties in both input orders, missing or invalid evidence, stdin and flag conflicts, JSON startup failures, byte limits, preserved history and unchanged default requests. Run isolated CLI and agent tests and repository truth checks.

## Review

Kind: spec
Reviewer: input_spec
Model: OpenAI GPT
Base: 5585a0a62b012aaf403901a91b4ab1601e27996c
Head: 85b49962969b4b2a483ade7b5c5c4d4258a7ac70
Date: 2026-12-20
Verdict: approve-with-changes

1. [minor] Specify repeated query terms. Fixed in 728b78b0 by counting each occurrence and specifying the expected winner.

Questions:
- Can all three rankings be replayed? verified: the retained fixture contains both sets, questions, expected indices and frozen semantic rankings. Include it with the implementation.
- Can selection re-read the input? verified: startupPickerWanted requires a non-nil input for implicit selection. Withhold the consumed stream and cover the terminal case.

Kind: diff
Reviewer: in1
Model: OpenAI GPT
Base: 5585a0a62b012aaf403901a91b4ab1601e27996c
Head: f77a64ad2eec51f593974d0e61df2faf197a8832
Date: 2026-12-20
Verdict: approve-with-changes

1. [minor] Isolate the question length and chunk count checks with passing and failing boundary values. Fixed in 49dbed84.

Kind: diff
Reviewer: in2
Model: OpenAI GPT
Base: 5585a0a62b012aaf403901a91b4ab1601e27996c
Head: f77a64ad2eec51f593974d0e61df2faf197a8832
Date: 2026-12-20
Verdict: approve

Note: Verified the ranking replay, recording backend, session handling and cancellation with a real pipe.
