# ZFS allocation control

Run `make zfscheck` from the repository root with the [demo prerequisites](../../README.md#run-the-demo). The disposable guest runs two 2,880-cycle trials, samples every 240 cycles and replaces the snapshot every 120 cycles in the second trial. Run this separately from database benchmarks to avoid skewing their timings.

```sh
GRAFT_ZFS_CYCLES=120 make zfscheck
make zfscheck > zfscheck.log 2>&1
```

The Make target accepts 120 to 10,000 cycles per trial. To run a custom experiment in an existing disposable lab guest from `/tmp/graft-lab`, use the Python entry point directly.

```sh
sudo python3 -B tools/zfscheck/run.py --cycles 1500 --interval 250 --rotate-every 60
```

Each trial creates a private sparse 1 GiB file and a new pool with 4 KiB sectors. The first trial keeps one seed snapshot. The second replaces it at the selected interval. Both create a mounted clone, write and sync 64 KiB, then destroy the clone on each cycle. Add `--no-write` to measure the same operations without a payload. The experiment accepts up to 10,000 cycles per trial. It does not use the lab's `graft` pool.

Each JSON sample checks for exactly the pool root, seed and current snapshot, forces three pool syncs, then records allocation, pending frees and the allocated byte column from `zdb -bbLP`. Compare changes from cycle zero to the final sample after 20 seconds of cooldown. Inspect plain file bytes and pending frees separately. Space maps and pool history contribute to metadata. Do not sum overlapping categories. A nonzero exit or a missing pool removal record invalidates the pair. If ownership checks prevent cleanup, dispose of the guest.

This measures filesystem bookkeeping with an empty source and a fixed write set. It cannot establish PostgreSQL or CSI overhead or predict when a larger pool will reach steady state.

Run offline tests with `python3 -B -m unittest discover -s tools/zfscheck`.
