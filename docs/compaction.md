# Cold-node compaction

A long task grows an exploration graph of hundreds of intents and facts. The planner reads
that graph every round, and the flat "recent facts / recent done intents" lists cannot carry
all of it: past a point the prompt either truncates arbitrarily or bloats until the model
stops attending to the goal. Compaction is how the settled part of the graph stops costing
prompt space without being deleted.

A **digest** is a node the compactor writes: one LLM-written paragraph that synthesises a
connected block of cold facts and settled intents, stored next to the originals, which are
never removed. The planner reads the digest body instead of the folded members, and can
walk back to any member by id with `expand_digest` / `node_detail`. It is a *lossless*
fold in that sense — the graph is unchanged, only what the overview shows changes.

The `cold-digest §n` references in the code comments point at the original design note, which
is not in this repository; this document is the description to read instead.

```
cold nodes #12 #28 #31 (settled, inactive ≥6 rounds)
      │  grouped because they are connected by real edges
      ▼
  one-request compression  ──►  digest node (body + member ids)
      │                                        │
      └── covers edges (digest → each member) ─┘   source of truth for "what is folded"
```

## 1. Vocabulary

| Term | Meaning | Where |
| --- | --- | --- |
| Planner round | One planner wake-up. `explorations.round_no` is bumped once per round | `db/digest.go:17` `BumpRound` |
| **Hot** | A node that can still influence the next decision (see §2) | `agent/coldgraph.go:105` `hotSet` |
| Cold-eligible | Foldable kind (intent/fact only) that is not hot | `agent/coldgraph.go:136` `structuralCold` |
| `cold_since_round` | The round a node *first* went cold; cleared when it turns hot again. Never re-stamped, so it measures continuous cold, not "last seen hot" | `agent/coldgraph.go:161` `computeStampOps` |
| Eligible-cold | Cold-eligible **and** cold for ≥`R` rounds | `agent/coldgraph.go:183` `eligibleCold` |
| Digest | Node `kind='digest'`, `state='active'`, `origin='compactor'` carrying the body | `db/digest.go:122` `AddDigest` |
| Covers edge | `rel='covers'`, digest → member. The only authority for "which digest folds node X"; filtered out of all grouping/reachability math | `db/constants.go:39`, `agent/coldgraph.go:63` |
| Member / anchor | Members are folded and covered. Anchors are outside parents passed to the compressor as context — never members, never covered | `agent/coldgraph.go:196` `block` |
| Signature | SHA-256 over member ids + their `content_version`, plus anchors + versions. Equal signature = identical input = reuse the stored body, skip the LLM | `agent/coldgraph.go:285` `blockSignature` |
| Generation | 1 for a fresh fold; for a merge across existing digests, `max(generation of overlapping digests) + 1` | `agent/compaction.go:349` `generationFor` |

## 2. What counts as hot

A node is hot if **any** of these holds (`agent/coldgraph.go:105`):

1. it is a live intent — state `open`, `running` or `paused` (paused counts: it may resume);
2. it is an **ancestor** of a live intent, walking upstream through parent edges — so any live
   branch keeps its whole causal chain hot;
3. it is a **direct child** of a live intent — freshly produced facts whose verdict is not in yet.

Everything else is cold-eligible, with two hard exclusions: only `intent` and `fact` nodes may
be folded (`agent/coldgraph.go:97`), and `goal` / `finding` / `hint` / `begin` / `digest` never are.
Findings are the deliverable and the goal is the task's reason for existing; a digest over them
would be a summary of the answer replacing the answer.

## 3. The three modes

`OnPlannerRound` (`agent/compaction.go:116`) is the only entry point, called at the top of every
planner round (`agent/planner.go:583`).

| Mode | When | Cost | What it does |
| --- | --- | --- | --- |
| `maintain` | Every round, synchronous | A few queries, **no LLM** | Bump `round_no`, recompute hot/cold, apply `cold_since_round` stamps, count eligible-uncovered nodes and active digests |
| `minor` | Threshold hit, background | One call per block | Fold only the not-yet-covered eligible-cold set into new segments (tiered append). Existing digests untouched. If the run pushes the active digest count to ≥`M`, `major` runs in the same detached run to merge the fragments |
| `major` | Threshold hit, background | Zero calls for unchanged blocks | Re-derive the grouping over **all** eligible-cold nodes from source, then reconcile by signature: unchanged → reuse, stale → supersede, new/changed → compress. This is where fragments of one direction merge and where blocks that "later became connected" unify |

## 4. Thresholds and defaults

Set in `NewCompactor` (`agent/compaction.go:57`) and `defaultColdParams` (`agent/coldgraph.go:45`);
they are constants today, not settings.

| Knob | Default | Effect |
| --- | --- | --- |
| `N` (minor trigger) | **20** | Uncovered eligible-cold nodes needed to start a minor run |
| `M` (major trigger) | **8** | Active digests needed to start a major run (major wins if both fire) |
| `R` (debounce) | **6** rounds | A node must be continuously cold for this many rounds before it is foldable |
| `K` (min block) | **2** | Components smaller than this are not folded; a block that falls below `K` mid-run is skipped |
| Cooldown | **60 s** per task | `lastRun` gate between background runs (`agent/compaction.go:373` `tryStart`) |
| Max duration | **5 min** | Hard cap on one background run; the run uses `context.WithoutCancel` so it outlives the planner round that started it |
| `MaxTokens` | **1500** | Per compression call (`agent/compaction.go:619`) |
| `cold_digests` cap | **15** | Digests shown inline in `graph_overview`; older ones are bare ids |

One compaction per task at a time: a `running` map holds the per-task lock, so a slow run makes
the derived state lag rather than run twice.

## 5. Grouping: two passes of union-find

`group` (`agent/coldgraph.go:210`) partitions the eligible set into blocks that the compressor can
synthesise coherently, because compressing unconnected nodes produces a list, not a conclusion:

1. **Edges.** Union cold nodes joined by a real exploration edge (covers edges are excluded at
   graph construction, so the derived layer can never distort causality).
2. **Shared parent.** Leftover *singletons* that share a common direct parent are unioned —
   this rescues the "hot hub with a fan of dead leaves" shape, where nothing connects the leaves
   to each other but they were all explored from one intent. This pass never re-shuffles an
   already-formed ≥2 block, and a digest node is never used as an anchor.
3. Components smaller than `K` are dropped (a lone node is not worth a request).
4. Each surviving block carries its **anchors**: external parents, non-members, passed to the
   compressor as "what this area was explored from" context.

Blocks are emitted sorted by smallest member id, so the same graph produces the same blocks —
which is what makes the signature comparison in `major` meaningful.

## 6. The liveness recheck

Grouping happens, then the LLM call takes seconds, and the graph does not stand still while it
runs. Before a digest is written, `foldBlock` (`agent/compaction.go:317`) re-reads the graph and
drops any member that has **revived** (is hot again). If what remains is below `K`, nothing is
written and those nodes stay in the hot region. So a digest can never cover a hot node, and a
node cannot be hidden from the planner while it is still being worked on.

`major` applies the same discipline at a coarser level: **stale digests are superseded before new
ones are written** (`SupersedeDigests`, `db/digest.go:201`), atomically deleting their covers edges
and setting state to `superseded` (the node is kept so `node_detail` can still resolve it). Order
matters: writing first would leave a member covered by both an old and a new digest for a moment,
and one-member-one-digest is the invariant the whole fold rests on.

## 7. What the planner actually sees

- `graph_overview` returns `cold_digests: [{id, body, member_count}]`, newest member first, capped
  at 15; truncated older digests appear as ids in `cold_digests_more` (`agent/tools.go:707`).
- A member folded into an **active** digest and still cold is omitted from `recent_facts` /
  `recent_done_intents` — otherwise the fold would buy nothing (`agent/tools.go:597`).
- `expand_digest(id)` restores one level: the member compact list (`agent/tools_digest.go:7`).
  `node_detail(id)` reaches any single node, including a superseded digest.
- Inherited cross-task sources render their **own** folded view read-only
  (`agent/tools.go:928`), so referencing another task's graph does not re-inflate the prompt.

## 8. Provider refusals park the pass

A compression is a bare `prov.Complete` call, so it can be refused like any other call. Two
behaviours matter (`agent/compaction.go:91` `parkIfRefused`, `:82` `held`, `:317` `foldBlock`):

- An ordinary failure logs `[compaction] compress failed` and the run continues with the next block.
- A refusal the hold classifier (`SetHoldClassifier(refusalResume)`, wired in
  `server/task_llm.go:839`) identifies as naming a window **no retry could wait out** — a daily
  quota — sets `deniedUntil` and stops the run:

  ```
  WARN [compaction] provider refused until its window reopens; compaction parked exp=22 until=2026-12-05T00:00:00.000Z
  ```

  `OnPlannerRound` then returns immediately while held, and every later block is skipped. Without
  this, each cold block spent a fresh request on the same closed window — 3 pointless calls per
  block, ~10 s per block, and on the task that exposed it the folded-block boundary climbed
  426→506 in a few minutes. The hold only ever moves **later** — a second refusal never shortens
  a window already known.

## 9. Where the code is

| Concern | File |
| --- | --- |
| Pure algorithms — hot set, stamps, eligibility, grouping, signature | `agent/coldgraph.go` |
| Modes, triggers, compression prompt, liveness recheck, parking | `agent/compaction.go` |
| Persistence — round counter, stamps, versions, digests, covers edges | `db/digest.go` |
| Planner fold view and restore tools | `agent/tools.go`, `agent/tools_digest.go` |
| Wiring per task | `server/task_llm.go:836` (`agentsForTask`) |

Storage touched: `explorations.round_no`, `exploration_nodes.cold_since_round`,
`exploration_nodes.content_version`, new `exploration_nodes` rows of kind `digest`, and
`exploration_edges` rows of relation `covers`.

## 10. Verifying behaviour

Unit tests run without a database or a provider:
`agent/coldgraph_test.go` (hot/cold, grouping, signatures) and `agent/compaction_hold_test.go`
(parking on a refusal window, ignoring failures that name no window, resuming after it),
`agent/compaction_thinking_test.go` (the thinking-mode retry).

To watch it live, the log lines are the interface:

| Line | Meaning |
| --- | --- |
| `[compaction] compress failed` | One block failed; the run continues |
| `[compaction] provider refused until its window reopens; compaction parked …` | Quota refusal; the pass is parked until the named reset |
| `[compaction] supersede failed` / `add digest failed` / `maintain failed` | Bookkeeping failure; state converges on a later round |
