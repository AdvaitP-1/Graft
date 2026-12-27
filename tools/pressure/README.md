# Storage pressure and manager recovery

Run `make pressure` from the repository root with the [demo prerequisites](../../README.md#run-the-demo). Use the host runner. It creates a fresh, single-node Lima guest, loads a synthetic fixture and removes the guest on exit. The checks require the default K3s Pod network and the ZFS storage class from the demo.

## What the lab proves

1. **Image pull and cached startup.** Remove the seed image after the seed Pod exits. Verify the next branch actually pulls its image and the following branch reuses it. Time both requests through Ready and an authenticated count of all 100,000 customers. The query uses TLS over loopback inside the database Pod. A single pair of timings is a diagnostic sample. For end-to-end client times use the [migration workload](../workloads/README.md).
2. **A full clone.** Lower one clone's ZFS quota to 24 MiB above its private allocation. A migration that creates a 65,536 row unlogged table must fail with a storage error. Verify the sibling still serves the original rows. Restore the original quota, retry the same migration and check that the new table exists only in the target database. The shared pool retains headroom. This experiment does not establish recovery after total pool exhaustion.
3. **A full namespace budget.** Cap storage requests at the existing 6 GiB for the seed and two branches. A third branch must fail to allocate and withhold its client Secret. Release the quota, require the same request to serve the fixture, then delete it and check for leaks.
4. **Manager API outage.** Block only the two manager Pod addresses from reaching the API server in the guest. Submit a deletion, a creation and a ten second request. Verify lease renewal stops, the existing volume remains and the queued requests allocate no resources. Restore connectivity and require the short request to expire, the deletion to finish and the queued branch to become usable. Verify the survivor retains its original claim and data. The Kubernetes API remains available to the independent lab observer.
5. **Teardown.** Require empty branch, credential, workload and storage inventories. Check the backend directly after deleting the source.

The two failure injection helpers run in subshells and restore the previous quota and firewall state on errors. Run `go test ./tools/pressure` for isolated rollback tests with simulated commands.
