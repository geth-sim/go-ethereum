# Best parameters

Recommended starting points for Geth v1.17.10 state-replay experiments.
The evidence below comes from mainnet genesis-to-6M performance runs on
Pebble with Snappy. These are explicit configurations, not universal optima or
automatic CLI presets. See the [README](../../README.md#configuration-and-restart)
for option definitions, defaults, cache allocation and build instructions.

## Authentication

All authentication optimization flags currently default to OFF. Set the
recommended options explicitly; unrelated authentication options stay OFF.

| Configuration | Settings | Evidence and limits |
| --- | --- | --- |
| H baseline | `-scheme H -auth none -auth-cache 0` | H retains native Keccak authentication. |
| Plain key comparison | `-scheme VP`, `PV` or `Outward`, with `-auth none -auth-cache 0` | Isolates key placement without custom authentication. |
| VP*/PV* myHashCache | `-scheme VP` or `PV`, with `-auth keccak -auth-mode full -auth-cache 4096 -auth-cache-mode unified -auth-workers 16 -myhash-parallel-reads=true -myhash-cache-write=true` | The two optimizations together improved both archive runs without increasing the cache budget. Those runs did not isolate each optimization; non-archive benefit requires a separate ON/OFF comparison. |
| Outward GLS | `-scheme Outward -auth gls254 -auth-mode incremental -auth-cache 0 -auth-workers 16 -gls-batch=true -gls-node-reuse=true` | Use the optimized, cache-free configuration. Requires a GLS-enabled build; batch mode requires zero authentication-cache budget. |

Do not enable myHash options for GLS or vice versa.

The measured Outward layout uses `-epoch 128 -state-depth 3 -storage-depth 2`.
Measurements used `-owner-id prefix` and disabled path-overflow simulation.
The prefix mode does not resolve owner collisions; sequential owner IDs and
overflow simulations change storage layout and need separate comparisons.

## Shared comparison settings

Use the same settings across candidates, changing only the factor being studied:

```text
-db-engine pebble -compression snappy
-cache 4096 -db-cache -1 -trie-cache -1
-snapshot=false -snapshot-cache 0 -prefetch=false
-store-chain-data=false -measure=false -db-measure=false
-batch 256 -block-delay 0s
```

The measured runs used `GOMAXPROCS=32`, `GOGC=100` and `GOMEMLIMIT=off`.
These are reproduction settings, not a claim that 32 threads is best on every
machine. The 4096 MiB myHash cache is **additional** to the 4096 MiB base budget;
H and the cache-free GLS configuration do not receive this extra cache.

Snapshot/prefetch OFF exposes trie-storage behavior. It is an experimental
control, not a recommendation for maximum production-node throughput. Compare
ON configurations as a separate group with matching cache allocations.

## Retention and reproducibility

- Archive: use `-archive=true`. With snapshots OFF, automatic allocation is
  2048 MiB DB and 2048 MiB clean trie. Outward GLS remained faster than the
  optimized VP*/PV* myHashCache configurations in the measured archive runs.
- Non-archive: use `-archive=false -checkpoint-interval 0`. Automatic allocation
  is 2048 MiB DB, 1024 MiB clean trie and 1024 MiB dirty trie. Native GC runs
  during replay; the restart checkpoint is written on clean stop. H was faster
  than Outward GLS at 6M, while Outward used less disk space and produced fewer
  compaction writes. Do not assume the archive speed ranking applies here.
- Preserve explicit options, runtime settings and build provenance in each
  experiment plan, even when they match CLI defaults. Use the same OS-cache
  preparation policy; the measured runs used `-drop-os-cache` before every run
  ([setup](../../README.md#os-cache-reset)). Result headers record effective
  options and filesystem usage. Single runs do not quantify run-to-run variance.
