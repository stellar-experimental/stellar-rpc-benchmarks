# Run JSON schema v1

One JSON file per benchmark run at `docs/runs/<run_id>.json`, listed in the manifest
`docs/runs/index.json`. The viewer renders any file conforming to this schema.

## Statistical conventions (non-negotiable)

- Every reported value = **median across the 5 runs**; spread = min–max; the raw 5-run
  array is kept alongside (`r`).
- Percentiles are per-run values from the CSVs, aggregated the same way — **never average
  percentiles across runs**.
- Nothing interpolated or smoothed; every rendered number must trace to a raw CSV field.
- Derived rates (throughputs) are computed **per run** from raw fields, then aggregated
  (median/min/max) — never derived from already-aggregated medians.
- All durations are **nanoseconds** (ints from the CSVs; derived rates may be floats).

## Value shapes

```
V        = { "m": <median>, "lo": <min>, "hi": <max>, "r": [<run1>..<run5>] }
StageAgg = { "total": V, "p50": V, "p90": V, "p99": V, "max": V, "n": int, "n_items": int }
```

`StageAgg` maps the CSV columns `total_ns,p50_ns,p90_ns,p99_ns,max_ns` → `total,p50,p90,p99,max`.
`n` / `n_items` are taken from run 1 and must be constant across runs (warn if not; for
query `events` rows, `n_items` may vary — keep the per-run array as `items_r`, see below).

## Top level

```jsonc
{
  "schema_version": 1,
  "run_id": "pubnet-2026-07-13",          // slug; file is runs/<run_id>.json
  "run_name": "Pubnet — 4 sampled chunks (user-dev-063a)",
  "run_date": "2026-07-13",
  "machine": {                             // parsed from machine-metadata.txt
    "raw": "<file verbatim>",              // required; parsed fields below best-effort
    "instance": "m6id.2xlarge", "instance_id": "i-…", "cpu": "…", "vcpus": 8,
    "mem": "30Gi", "os": "…", "kernel": "…", "fsync_probe": "…", "captured_at": "…"
  },
  "build": { "commit": "<sha>", "branch": "<name>", "go": "…", "rust": "…",
             "version": "v20.3.1-412-g…", "build_timestamp": "…" },
             // commit/branch/go/rust from the machine-metadata `repo:` line; when a
             // campaign bundle carries run.json (or the older invocation.json), its binary.{commitHash,
             // branch,version,buildTimestamp} override commit/branch and add
             // version/build_timestamp (the structured binary identity wins).
  "hardware": {                            // optional; verbatim from metadata.json (campaign bundles)
    "instance_type": "m6id.2xlarge", "instance_id": "i-…",  // instance_* omitted off EC2
    "uname": "Linux 6.8.0-1015-aws x86_64", "cpus": 8, "mem_total_kb": 32000000  // mem_total_kb omitted on non-Linux
  },
  "hostname": "user-dev-063a",             // optional; metadata.json (fallback: run.json, else invocation.json)
  "dataset": {
    "kind": "pubnet" | "synthetic",
    "description": "<human sentence>",
    "units": "chunk" | "profile",
    "unit_label": "Chunk" | "Profile",
    "unit_order": ["3000","5000","6100","6345"],   // display order
    "unit_meta": { "<unit>": {
      "ledgers": int, "txs": int, "events": int,   // from cold driver run1 n_items
      // pubnet extras:    "seq_start": int, "seq_end": int   (chunk*10000+2 … +9999)
      // synthetic extras: "model": "SAC transfer", "tps": 10000, "tx_per_ledger": 6000,
      //                   "pack": "19.5 GiB", "source_chunks": "1"   (from --unit-facts sidecar)
    } },
    "sets": { "<dataset>": "<set>" | null }  // optional; bundles with a metadata.json only. A bundle
                                           //   without one predates campaigns and reads legacy_set.
                                           //   The <set> segment of each manifest dataset's location
                                           //   (…/synthetic-ledgers/<set>/<profile>/…), null when the
                                           //   location names none. summary.html reads a profile's
                                           //   sizes from docs/dataset-sizes.json sets[<set>]; a run
                                           //   without this key (converted before it existed) reads
                                           //   that file's legacy_set; a null or unknown set shows
                                           //   no sizes — never another set's same-name profile.
  },
  "campaign": {
    "reps": 5,
    "vocabulary": "old" | "new",           // auto-detected: chunk_wall ⇒ old, backfill_wall ⇒ new
    "source_gcs": "gs://…",                // optional; legacy — new runs carry source_uri
    "source_uri": "s3://…" | "gs://…",     // optional; the published bundle this run was
                                           //   converted from (the viewer's "Source data" link)
    "notes": "…",                          // optional
    "close_interval_ns": 2000000000,       // optional; ledger close schedule in ns, 0 = unpaced.
                                           //   From metadata.json campaign.close_interval (a Go
                                           //   duration, e.g. "2s"/"600ms"/"0"), else the hot
                                           //   run.json/invocation.json --close-interval flag. Absent when
                                           //   no manifest records it (legacy bundles).
    "phase": 1,                            // optional; campaign layout only. The campaign's GOAL
                                           //   phase, a label: a number for phases 1-3, a
                                           //   string after ("3b"). The phase whose block time
                                           //   equals close_interval_ns exactly (2 s → 1,
                                           //   1 s → 2, 600 ms → 3, 900 ms → "3b"), else the manifest's
                                           //   campaign.query_phase when it names a phase (an
                                           //   unpaced query campaign has no pace to read it
                                           //   from). Absent when neither says. The pace wins if
                                           //   both do — but the runner refuses a config where
                                           //   they disagree, so they should not.
                                           //   `checks` is NOT derived from this: block_keepup
                                           //   comes from close_interval_ns alone, so an unpaced
                                           //   run with a phase still earns no keep-up check.
    "phase_targets": [ { … }, … ],         // campaign layout only; the full phases target
                                           //   table, copied verbatim at convert time — see
                                           //   "Phase 1/2/3 performance targets" below.
    "query_load": { … },                   // campaign layout only, and only when the run carries
                                           //   open-loop query cells; targets.json's query_load
                                           //   block copied verbatim: the 0.5/1/2 ladder, the
                                           //   sla family (one floor and one p99 per endpoint
                                           //   and tier), the e2e_probe family (getTransaction's
                                           //   demand floors per profile × phase and its in-RPC
                                           //   budget), and the derivation inputs (aggregate
                                           //   rate and mix) — see "queries" below.
    "query_cli": "tiered" | "data-dir",    // optional; present when the run has open-loop query
                                           //   cells: the bench that wrote them. tiered = `bench
                                           //   query cold|hot` (reads through the read view);
                                           //   data-dir = `bench query --data-dir`
                                           //   (stellar-rpc#1070; through the daemon's JSON-RPC
                                           //   handlers). "mixed" when the legs disagree. Absent
                                           //   on runs converted before it existed (all tiered).
    "query_ledgers_limit": 1,              // optional; the --ledgers-limit of the data-dir getLedgers
                                           //   legs (run.json flags), the page size their cells
                                           //   measured. The SLA shape is query_load.derivation.
                                           //   ledgers_span; the site names the page size when the two
                                           //   differ. Absent on tiered runs.
    "gomemlimit": {                        // optional; the GOMEMLIMIT of the bench processes, from
      "bytes": 53084160000,                //   metadata.json campaign.gomemlimit. auto = 80% of
      "source": "auto" | "off",            //   MemTotal; off = no limit (bytes 0). Absent on runs
      "mem_total_bytes": 66356318208       //   whose bundle predates the gomemlimit setting.
    },
    "name": "phase1-synthetic-minspec",    // optional; metadata.json campaign.name
    "config_file": "…​.toml",              // optional; metadata.json campaign.config_file
    "config": { … }                        // optional; remaining metadata.json campaign knobs,
                                           //   passed through opaquely — read a key, never the
                                           //   shape. Open-loop bundles carry ingest/query/runs/
                                           //   query_duration/query_phase/workers/hot_num_ledgers/
                                           //   ref/built_commit, and storage (each store's parent
                                           //   directory) when the campaign set [storage];
                                           //   closed-loop ones carry
                                           //   query_concurrency/cold_iters/hot_iters in place of
                                           //   query_duration/query_phase. Both generations exist
                                           //   among the published runs.
  },
  "checks":                                 // this run's PRIMARY pass/fail semantics AS DATA
    { "kind": "query_sla",
      "targets_ns": { "<qtype>": { "hot": int, "cold": int } },
      "floors_rps": { "<qtype>": float },
      "label": "query p99 ≤ the per-endpoint SLA at the SLA rate", "applies_to": "queries" }
  | { "kind": "query_e2e_probe", "threshold_ns": 10000000,
      "label": "getTransaction in-RPC p99 ≤ 10 ms at the demand-derived rate",
      "applies_to": "queries" }
  | { "kind": "block_keepup", "interval_ns": 600000000,
      "label": "600 ms block model", "applies_to": "ingest_hot" },
      // block_keepup interval_ns: the legacy synthetic layout keeps the constant
      // 600 ms model. The campaign layout derives it from close_interval_ns —
      // label "Phase 1 block model (2 s)" on an exact phase match, "1.5 s pace"
      // otherwise. An unpaced campaign run emits no block_keepup check.
      // query_sla targets_ns and floors_rps are docs/targets.json
      // query_load.sla verbatim: one arrival rate and one p99 per endpoint and
      // storage tier, the same table for every phase and every profile.
      // query_e2e_probe threshold_ns is query_load.e2e_probe.in_rpc_p99_ns.
      // LEGACY: runs converted before 2026-09-01 carry a single
      // "query_p99_threshold" check in place of both, with one
      // "threshold_ns": 500000000 for every endpoint, tier and phase. Match on
      // kind, and treat it as the SLA family's check.
  "checks_all": [ … ],                      // EVERY check the run earns, primary first
      // A run can earn more than one: a paced campaign that also swept queries
      // is judged on keeping up with the block model (applies_to "ingest_hot"),
      // on the read-path SLA, and on getTransaction's end-to-end budget — three
      // questions about two sections, so TWO entries share applies_to
      // "queries". Each entry has the shape of "checks", and checks_all[0] IS
      // "checks" — the single object stays for readers written before the list,
      // and for the published runs that predate it. Read a verdict by matching
      // kind (applies_to alone no longer picks one out); treat an absent
      // checks_all as the one-element list [checks].
  "sections": ["ingest_cold", "ingest_hot", "queries", "golden"],  // exactly the keys present
  "ingest_cold":  { … }, "ingest_hot": { … },
  "queries": { … },                        // pubnet only
  "golden":  { … }                         // pubnet only
}
```

A viewer encountering an unknown section name or unknown stage row must degrade to a
generic table view — never crash.

## Phase 1/2/3 performance targets (campaign layout)

The performance program defines three load phases for hot ingestion. The numbers are
public (stellar/stellar-rpc issues #872–#874) and live in **`docs/targets.json`** — the
single source of truth shared by the converter, the reports viewer (`docs/app.js`), and
the latency model (`docs/latency-model.html`). Edit a target once, there: the viewer and
model fetch `targets.json` live, and the converter reads it to fill `PHASE_TARGETS`.
`targets.json` also holds the fixed E2E constants: the assumed client↔RPC network round
trip (`fixed_estimates.network_rtt_ns`) and the two in-RPC handler estimates
(`fixed_estimates.send_tx_p99_ns`, `fixed_estimates.get_tx_p99_ns`). The E2E formula
follows the transaction lifecycle: `e2e = rtt/2 + send_tx + block_time*block_count +
ingest + rtt + get_tx`. The network legs are hardcoded constants — half a round trip
carries the submission request (the response is off the critical path), a full round
trip carries the getTransaction call — so no slice depends on a measured client↔RPC
network time.

The converter matches a campaign run's phase from `campaign.close_interval_ns`:
`2000000000` → phase 1, `1000000000` → phase 2, `600000000` → phase 3. The match must be
exact. Any other paced value gives a pace-only run with no phase. An unpaced run (0 or
absent) gets no phase and no keep-up check.

The converter copies the full phases table into `campaign.phase_targets` of every
campaign-layout run. That baked copy pins each run to the targets in force when it was
converted and lets the viewer degrade gracefully offline; the live viewer/model prefer
`targets.json` and use the baked copy only as a fallback. Each entry has:

```jsonc
{ "phase": 1,                        // the phase label: a number for 1-3, a string after ("3b");
                                      //   compare labels as strings, never compute with them
  "block_time_ns": 2000000000,        // the phase block time; also the keep-up budget
  "e2e_budget_ns": 5000000000,        // end-to-end budget (externalized → client);
                                      //   context only — this benchmark does not measure it
  "ingest_p99_target_ns": 905000000,  // ingest-slice target (meta available in captive
                                      //   core → ingested in RPC) — the row this benchmark
                                      //   measures as per-ledger ingest_total p99. When a phase
                                      //   omits it (phase 2), the converter derives it from the
                                      //   e2e budget: e2e = 25ms + 10ms + block_time*block_count
                                      //   + ingest + 50ms + 10ms.
  "workloads": [                      // the three model workloads at this phase
    { "name": "SAC transfers", "tps": 3000, "tx_per_ledger": 6000 }, … ],
  "orgs": 10,
  "retention": "3 months" }
```

Phases apply to hot ingestion only. Cold ingestion (backfill) has no phase and no
targets. Legacy layouts (pubnet, synthetic) never carry `phase` or `phase_targets` —
their output is byte-identical to before this field existed.

## Sections

All stage names are **kept exactly as they appear in the CSVs** (no renaming across
vocabularies). The `campaign.vocabulary` + `dataset.kind` tell the viewer which named
renderers apply; anything unrecognized renders generically.

```jsonc
"ingest_cold": { "<unit>": {
  "driver": { "<stage>": StageAgg },      // every driver.csv row EXCEPT peak_rss_bytes
                                          //   old: chunk_wall, chunk_total, ledgers_total, txhash_total, events_total
                                          //   new: backfill_wall, index_rebuild, chunk_total, ledgers_total,
                                          //        txhash_total, events_total, cold_extract
  "files": { "ledgers"|"txhash"|"events": { "<stage>": StageAgg } },  // every non-driver *.csv, every row
  "derived": {                            // per-run then aggregated
    "ledgers_per_s": V,                   // ledgers / wall     (wall = chunk_wall old, backfill_wall new)
    "tp_ledgers": V, "tp_txs": V, "tp_events": V   // unit_meta count / {type}_total per run
  },
  "peak_rss_bytes": V                     // optional; see "Peak RSS" below
}}

"ingest_hot": { "<unit>": {
  "driver": { "<stage>": StageAgg },      // old: chunk_wall, ingest_total, read_blocked
                                          // new: ingest_total, run_wall
                                          // + optional pace_lag (see below), present iff paced
                                          // (the peak_rss_bytes row is lifted to the sibling field below)
  "phases": { "<stage>": StageAgg },      // hot.csv rows: extract, ledgers, txhash, events, commit, apply
  "derived": { "ledgers_per_s": V },      // ledgers / wall     (wall = chunk_wall old, run_wall new)
  "peak_rss_bytes": V                     // optional; see "Peak RSS" below
}}
```

### Peak RSS

`peak_rss_bytes` is the process **peak resident-set size in BYTES** — a memory
high-water-mark gauge, not a latency distribution. A leg dir's `run.json`
(stellar-rpc#1066) carries it as `peakRssBytes`; older bundles carry it in
`driver.csv` as a `peak_rss_bytes` row whose gauge value is replicated across the
`*_ns` columns. The converter reads `run.json` first, else that row, and stores it as a plain `V` (median/min/max/`r`
across the reps) that is a **sibling of `driver`**, not one of its `StageAgg`
rows — the ns column names do not apply to a byte gauge, so it is deliberately not
shoehorned into `StageAgg`. Present iff every rep has a value from one of the
two sources; omitted entirely otherwise (never zero-filled). Compare it
against the box RAM (`hardware.mem_total_kb`, or the parsed `machine.mem`) to read
memory headroom. The viewer surfaces it in the synthetic report's dataset section
(peak RSS per profile, cold and hot, against the box's RAM ceiling); a run without
the field renders exactly as before.

`driver.pace_lag` is the optional per-ledger **lag behind the close schedule** on a
paced hot run: for each committed ledger, `max(commit_time − due_time, 0)`. Its
distribution **includes the zero-lag samples** (on-time ledgers), so `n` = `n_items`
= committed ledgers and `p50 = 0` means the run was on schedule at least half the
time. Aggregated across run repetitions exactly like every other StageAgg. **Present
iff the cell is paced** (close-interval > 0); omitted entirely for unpaced cells.
Compare against `campaign.close_interval_ns`: `lag ÷ close_interval` = ledgers behind
tip. When a cell's runs are inconsistent (row present in some runs, absent in others),
the missing runs are filled with an all-zero (on-schedule) distribution and the
converter warns.

```jsonc

"queries": { "cold"|"hot": { "<unit>": {
  "<qtype>": {                            // qtype ∈ discovered per-type CSVs: ledgers, txpage, txhash, events
    // CLOSED-LOOP cells — a concurrency sweep. Every published run to date.
    "c<W>": StageAgg & {                  // from <qtype>.csv row total_c<W>; W discovered from row names
      "wall": V,                          // driver.csv row <qtype>_c<W> total_ns
      "ops_s": V,                         // n / wall, per run
      "items_s": V, "items_r": [int×5]    // events only: n_items / wall per run; raw per-run n_items
    },
    // OPEN-LOOP cells — one per paced target rate. The key is the rate token
    // verbatim as the CSV spells it ("r12.5", "r37.5", "r300"); cells are
    // ordered ascending BY VALUE, so r500 precedes r1000.
    "r<rate>": StageAgg & {               // from <qtype>.csv row total_r<rate> — the SCHEDULED
                                          //   latency (due→done). THIS is the headline percentile:
                                          //   it is coordinated-omission-correct, so a leg that
                                          //   falls behind its arrival schedule shows the queueing
                                          //   it caused. Never report service in its place.
      "target_rps": float,                // the rate this cell was paced at (the key, parsed)
      "service": StageAgg,                // service_r<rate> — the same requests' dispatch→done
                                          //   time; a secondary column, not the headline
      "wall": V,                          // driver.csv row <qtype>_r<rate> total_ns (leg wall clock)
      "achieved_rps": V,                  // driver row <qtype>_r<rate>_millirps ÷ 1000, per run
                                          //   (the row carries the rate ×1000 as an int in the
                                          //   duration columns, the way peak_rss_bytes carries bytes)
      "dispatch_lag": StageAgg,           // driver row <qtype>_r<rate>_lag — one sample per
                                          //   DISPATCHED request; zeros (on time) are kept, so
                                          //   p50 = 0 means the pacer held schedule
      "shed": V,                          // driver row <qtype>_r<rate>_shed n_items — requests
                                          //   dropped at the in-flight cap
      "mean_page_ns": V, "items_r": […]   // events only: service total ÷ n (a sequential
                                          //   subscriber's mean page latency); raw per-run n_items
    },
    "verdict_sla": {                      // open-loop only; sibling of the rate cells, see below
      "rate": "r75",                      // the cell whose target_rps IS this endpoint's SLA floor
      "target_rps": 75.0,                 // campaign.query_load.sla.floors_rps[<qtype>]
      "achieved_rps_m": 74.998,           // that cell's achieved_rps median (absent if unmeasured)
      "p99_ns": 60000000,                 // that cell's SCHEDULED p99 median
      "threshold_ns": 80000000,           // query_load.sla.p99_ns[<qtype>][<tier>] — the cell's own
                                          //   target: this row is txpage in the cold tier
      "pass": true                        // p99_ns ≤ threshold_ns — the SLA verdict
    },
    "verdict_e2e": {                      // txhash ONLY; a DIFFERENT requirement at a DIFFERENT rate
      "rate": "r1000",                    // the cell at this profile and phase's demand-derived floor
      "target_rps": 1000.0,               // campaign.query_load.e2e_probe.floors_rps.<profile>, at
                                          //   the phase's position in the phases table
      "achieved_rps_m": 999.998,          // that cell's achieved_rps median (absent if unmeasured)
      "p99_ns": 15000000,                 // that cell's SCHEDULED p99 median — CONTEXT, never judged
      "in_rpc": { "p99_ns": 5000000, "threshold_ns": 10000000, "pass": true },  // the only judged number
      "pass": true                        // == in_rpc.pass; there is no threshold_ns on this object
    }
  },
  "setup": { "<stage>": { …V of total_ns, "n_items": int } }   // driver rows belonging to no cell
                                          //   (open, evict, peak_rss_bytes) — i.e. matching neither
                                          //   *_c<W> nor *_r<rate>{,_millirps,_lag,_shed}. In an
                                          //   open-loop cell, open is the first leg's, evict sums
                                          //   every leg and rate of a rep, and peak_rss_bytes is the
                                          //   highest leg of a rep (conversions with query_cli).
}}}

"golden": { "<unit>": { "wall_ns": int } }   // golden-download-<unit>/driver.csv chunk_wall total_ns (single run)
```

### Query cells: two generations

The two cell shapes are the two load models, and a `<qtype>` entry carries one or
the other, never both — read the key prefix (`c` = concurrency, `r` = rate). Both come
from the same `stage,n,n_items,total_ns,p50_ns,p90_ns,p99_ns,max_ns` rows; only the
sweep axis differs. `txhash` also writes `found_r<rate>`/`miss_r<rate>` sub-stage
splits (as it wrote `found_c<W>`); the converter ignores them. Every optional
open-loop field (`service`, `wall`, `achieved_rps`, `dispatch_lag`, `shed`,
`mean_page_ns`) is omitted with a converter warning when its row is missing from any
rep — never zero-filled, so an `r`-array is always one entry per rep.

### Query verdicts: two families

An open-loop leg answers to **two separate requirements**, and carries one verdict for
each. They are measured at different rates and judged on different numbers, so a viewer
must render them apart — never as one row, and never as one pass/fail. Where every rate
and every latency target below comes from is recorded in
[`docs/sla-derivation.md`](docs/sla-derivation.md).

`verdict_sla` is the read-path SLA. Every endpoint has one. The judged cell is the one
paced at that endpoint's share of the sustained request-rate watermark
(`query_load.sla.floors_rps[<qtype>]`, the same rate in every phase and every profile),
and the judged number is the scheduled p99 against
`query_load.sla.p99_ns[<qtype>][<tier>]`. The tier keys are the SLA's data-age windows:
`hot` is Live (hot storage tier), `cold` is Recent (frozen-NVMe). The SLA's third window,
Historical (frozen-EBS), has no tier here — the boxes carry no EBS store, so no leg
measures it. Two cells of the same endpoint therefore carry different thresholds
(getTransactions: 60 ms hot, 80 ms cold), and a viewer must state each row's own number
rather than one number for the run.

`verdict_e2e` is the end-to-end-budget probe, and only `txhash` has one. The judged cell
is the one paced at the demand-derived floor for this profile and phase
(`query_load.e2e_probe.floors_rps.<profile>`, at the phase's position in the phases table), and the only judged number is
`in_rpc.p99_ns` against the 10 ms slice that getTransaction owns in the transaction
lifecycle. The object's `p99_ns` is the scheduled p99 of the same cell, carried as
context: it includes the client's queueing and the assumed network model, neither of
which that slice owns, so it has no threshold beside it and `pass` equals `in_rpc.pass`.

`txhash` sweeps both families in ONE leg, so its rate list is the union of the two
ladders, deduplicated and sorted. Where the two floors coincide — sac at phase 1, where
the demand floor is also 300 rps — one cell carries both verdicts, each judged on its
own number.

Both are emitted for campaign-layout runs that have a goal phase (see `campaign.phase` —
the pace, else the manifest's `query_phase`). Cells are matched to a floor by VALUE, so
the rate token's spelling never has to be guessed. The profile key is the dataset MODEL
name: the unit id minus its `-c<chunk>` suffix and minus the trailing per-ledger tx count
(`sac-6000-c1` → `sac`, `custom_token-3600-c1` → `custom_token`); only `verdict_e2e`
depends on it. Either object is omitted, with a warning naming its family, when the run
has no goal phase, no cell sits at that family's floor, or (for the probe alone) the
profile is unknown to `targets.json`. The data still converts.

`mean_page_ns` on the events cells is reported, never judged.

**LEGACY**: runs converted before 2026-09-01 carry a single `verdict_1x` in place of
both. It plays the SLA role — same fields, same meaning — and folds the in-RPC budget in
as its own `in_rpc` object judged at the SAME cell. Runs converted before 2026-08-31 also
carry a `page_budget` object beside it (getEvents' mean-page budget) and one 500 ms
`threshold_ns` for every endpoint and tier. Read `verdict_sla || verdict_1x` for the SLA
family, and treat a `verdict_1x.in_rpc` as the probe result when there is no
`verdict_e2e`.

## Manifest — `docs/runs/index.json`

```jsonc
{ "schema_version": 1,
  "runs": [                                // oldest date first
    { "id": "pubnet-2026-07-13", "name": "…", "date": "2026-07-13",
      "kind": "pubnet", "path": "runs/pubnet-2026-07-13.json" },
    { "id": "synthetic-2026-07-15", "name": "…", "date": "2026-07-15",
      "kind": "synthetic", "path": "runs/synthetic-2026-07-15.json",
      // Listing metadata — optional, additive (copied out of the run JSON by
      // manifest_entry so the run-index listing can filter/sort without
      // fetching every run file). Omitted when the run doesn't carry it; the
      // viewer must tolerate entries without any of these.
      "phase": 1,                          // campaign.phase
      "machine": "m6id.2xlarge",           // hardware.instance_type (fallback: parsed machine.instance)
      "hostname": "user-dev-063a",         // hostname
      "commit": "0f90d331…",               // build.commit (full sha)
      "branch": "bench-ci-775",            // build.branch
      // Per-profile hot ingest p99 (aggregated median, ns) in unit order —
      // copied from ingest_hot.<unit>.driver.ingest_total.p99.m. The listing's
      // facets view computes each row's pass/miss verdict from these against
      // the live phase goals in targets.json (the goal itself is never baked
      // here). Units without the stat are skipped; the field is omitted when
      // no unit carries it.
      "ingest_p99": [ { "unit": "sac-6000-c1", "p99_ns": 802546407 } ] } ] }
```

The converter inserts/replaces its run's entry keyed by `id` and re-sorts by date
ascending, so the manifest is stored oldest-first and both viewers' run selectors
list the earliest run first. The report viewer's landing page (bare `index.html`)
renders this manifest as the run-index listing — a faceted browser by default, a
sortable table behind `?view=table` — which presents runs newest-first (the table
defaults to date descending).

## Inputs — result-bundle layouts & manifests

The converter auto-detects the input bundle layout from its subdirectory names:

- **synthetic** — `synth-{cold,hot}-<profile>-run<R>`.
- **pubnet** — `ingest-{cold,hot}-<chunk>-run<R>`, `query-{cold,hot}-<chunk>-run<R>`,
  `golden-download-<chunk>` (a timed sourcing leg surfaced as the `golden` section).
- **campaign** — produced by the campaign CLI in `runner/` (the producer-side bundle layout
  is documented in `runner/README.md`). Timed dirs sit at the bundle root as
  `{ingest,query}-{cold,hot}-<dataset>-c<chunk>-run<R>`; the unit id is the composite
  `<dataset>-c<chunk>` (e.g. `sac-6000-c1`). Untimed prep dirs `golden-<dataset>-c<chunk>`
  are dataset preparation, **not results** — the converter skips them and warns. The
  `-c<chunk>-run<R>` suffix is what distinguishes this layout from flat pubnet dirs; it is
  orthogonal to `dataset.kind` (a campaign may carry pubnet or synthetic data).
  Open-loop query legs split one more level — `query-{cold,hot}-<unit>-<qtype>-run<R>`,
  each holding `<qtype>.csv` + its own `driver.csv` — where the closed-loop generation put
  every type's CSV in a single `query-{cold,hot}-<unit>-run<R>` dir. The converter picks
  the path per (tier, unit) from the dir names, so a bundle of either generation converts.
  A leg of `bench query --data-dir` (stellar-rpc#1070) holds `latency.csv`,
  `scenarios.csv` and `bench.txt` in place of `<qtype>.csv` and `driver.csv`; the
  converter maps them, per leg dir, onto the same rows: `latency_from_due`/`all` →
  `total_r<rate>`, `latency`/`all` → `service_r<rate>`, `start_delay`/`all` → the
  `_lag` row, and from `scenarios.csv` `elapsed_ns` → the wall row, `achieved_rps` →
  `_millirps`, `dropped` → `_shed`, and the summed `page_cache_evict_ns` → setup
  `evict`. Setup `open` is run.json's `setupNs.storeOpen`. It warns when run.json's
  `settings.tier` disagrees with the dir name, or a cold leg's
  `settings.pageCacheEviction` is not `requested`.

Every bundle also carries a free-text `*machine-metadata*.txt` at the root (parsed into
`machine`). A campaign bundle additionally carries **JSON manifests** — all optional and
additive, so manifest-less bundles convert unchanged:

- **`metadata.json`** at the bundle root (schema_version 1) — the campaign runner's record.
  Source of truth for run identity (`run_id` → default `run_id`; `started_at` → default
  `run_date`), the `campaign` config (incl. `close_interval` → `campaign.close_interval_ns`,
  and `query_phase` — the goal phase the runner resolved, which is what gives an UNPACED
  query campaign its `campaign.phase` and its query verdicts), the structured `hardware`
  object, and `hostname`. `datasets[].kind` is the dataset
  **transport** (`packs-local|packs-gs|packs-s3|bsb-s3|fixture`), not pubnet-vs-synthetic, and sets
  campaign display order. `datasets[].location` is the location the runner read; when the
  runner rewrote it to the pack generation of the ref, `datasets[].configured_location` holds
  the config's location (the converter ignores it). `finished_at` is absent until the campaign finishes (the runner
  writes the manifest up front), and `campaign.resumed` appears only on a bundle built
  across more than one `--resume` session. `status` (`running|finished|failed`) is
  additive and written the same way — `running` up front, rewritten at the end; bash-era
  bundles have none, so absent means unknown, not healthy.
- **`plan.json`** at the bundle root (schema_version 1) — the campaign as data: the
  ordered steps the runner intended to execute, with their ids, kinds, argv,
  dependencies, and derived paths. Runner-owned and additive; **the converter ignores it
  today**.
- **`leg.json`** in each timed `--out` dir (schema_version 1) — the runner's own
  completion sentinel, written after the benchmark process ends whether it succeeded or
  not: `id`, `argv`, `exit_code`, `started_at`, `finished_at`, `duration_ns`, and `error`
  on a failure. It supersedes the invocation.json-presence heuristic the bash runner used
  to decide what a `--resume` could skip — `invocation.json` is written by the process
  being measured, so a killed process leaves none. Runner-owned and additive; **the
  converter ignores it today**.
- **`host.csv`** in each timed `--out` dir (Linux runs only) — the runner's host CPU,
  memory and per-device disk samples, every 5 s while the leg ran (columns in
  `runner/README.md` § Campaign bundle layout). Runner-owned and additive; **the converter
  ignores it**, and skips it when it globs a leg dir's `*.csv`.
- **`invocation.json`** in each per-invocation `--out` dir (`schemaVersion` 1, camelCase
  keys — written by the four bench subcommands; stellar-rpc's `invocation.go` is the
  producer, merged as stellar-rpc#907). Source of truth for binary identity
  (`binary.{commitHash,branch,version,buildTimestamp}`) and the resolved subcommand
  `flags`; also carries `hostname`, `startedAt`/`finishedAt`, and — **on a failed run
  only** — an `error` field (a failed run still writes the manifest, so presence alone
  does not mean success; the converter warns loudly on an error-bearing invocation, whose
  CSVs are partial). The converter also accepts the snake_case spellings
  (`commit_hash`, `build_timestamp`) that pre-#907 drafts of the schema used. Consistency
  of the binary commit is cross-checked across invocations (and against
  `metadata.campaign.built_commit`); a mismatch warns.

Explicitly-passed CLI args (`--run-id`, `--run-date`, …) always win over manifest defaults.
Where free-text machine metadata and the structured manifests overlap, the **structured data
wins**: `hardware` supersedes the parsed `machine` instance/vcpus/mem, and `invocation.json`
binary identity supersedes the `repo:` line.

## Not run JSONs — `docs/txsub/**`

The files under `docs/txsub/` are **not** schema-v1 run JSONs: they are transaction-submission
harvest summaries committed verbatim from stellar-rpc-blaster's `scripts/tx-submission/harvest.py`
(an external contract), listed in `docs/txsub/index.json` and rendered by `docs/tx-submission.html`.
