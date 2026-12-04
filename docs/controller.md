# Controller (M3)

`skt-controller` (the manager in `cmd/main.go`) runs two reconcilers:

- **TuningPolicy** (`tp`, cluster-scoped): which nodes form a pool, what may change, within which bounds,
  how to judge the result. It counts the pool (`nodes`, `nodesWithoutAgent`, active symptoms) and, in
  `canary` or `rollout` mode, proposes one experiment at a time.
- **TuningExperiment** (`tx`, cluster-scoped): one change to one pool, driven through its phases.

The controller never touches a node. It writes desired values into `NodeTuningState.spec.parameters`
(tagged with the experiment name) and reads what the agents report in `status.applied`; the agents
(M2) write the kernel, keep the originals and restore them when a value leaves the spec.

## Policy

See `config/samples/skt_v1alpha1_tuningpolicy.yaml`. Essentials:

| Field | Meaning |
|---|---|
| `nodeSelector` / `podSelector` | the pool; netns-scoped keys (e.g. `somaxconn`) go into the pods of `podSelector` |
| `mode` | `observe` (default: count, propose nothing) · `canary` (test, then restore) · `rollout` (test, then the whole pool) |
| `approval` | `manual` (default): a person runs `kubectl skt approve` before the canary and before the rollout · `auto` |
| `allow` / `bounds` | keys that may change and min/max per key; tier C keys and `rp_filter` are refused at admission |
| `canary` | `nodes` (default 1) or `percent`; never more than max(1, 10%) of the pool; `minDuration` (1h), `minRequests` (10 000) |
| `slo` | Prometheus URL and per-node queries (label `node`): latency, error ratio, request rate; required unless `observe` |
| `rollback` | `window` (30s) and `consecutiveWindows` (3) |

## Phases

```
Proposed ─► AwaitingApproval ─(approve)─► Canary ─► Evaluating ─┬─ improved, mode rollout ─► AwaitingRollout ─(approve --rollout)─► RollingOut ─► Done
                                            │                   ├─ improved, mode canary / neutral ─► restore ─► Done
                                            │                   ├─ regressed ─► RolledBack
                                            │                   └─ inconclusive ─► Canary (up to 3 × minDuration) ─► Inconclusive
                                            └─ guard rail fails consecutiveWindows times / abort / agent rejects ─► RolledBack
```

1. **Propose.** The detector active on the most nodes wins; a detector whose last experiment did not
   improve waits 24 h. Values come from the agents' recommendations, filtered by `allow`, clamped by
   `bounds`. A pause of 10 min follows every experiment.
2. **Canary.** Ready nodes with an agent, symptomatic ones first, become canary; the rest are control.
   A pool of fewer than 2 such nodes ends `Inconclusive` without writing anything. The symptom rate of the
   canary over the last 15 min is recorded as *before*. If the agents do not report the values held within
   5 min, or reject them, the experiment rolls back.
3. **Guard rails, every `window`.** The canary is rolled back after `consecutiveWindows` bad windows in a
   row, where bad = p99 latency above control by more than `maxRegressionPercent`, or error ratio above
   control by more than `maxIncreasePP`. At once (no waiting for more windows): a canary node NotReady,
   another detector newly active on the canary and not on control, or a conflict/rejection from the agent.
4. **Verdict** after `minDuration` (from Prometheus, so a controller restart loses nothing): per window
   `canary/control − 1` for latency and the difference for the error ratio, paired, median with a
   bootstrap 95% CI (4 000 resamples, fixed seed):
   - `inconclusive`: fewer than 10 windows or fewer than `minRequests` served by the canary;
   - `regressed`: the error CI lies above `maxIncreasePP`, or the latency CI lies above 0;
   - `improved`: the latency CI lies below 0 **and** the symptom rate fell;
   - `neutral`: otherwise. Neutral changes are not kept: the pool stays uniform.
5. **Rollout** (mode `rollout`): one more node per window, with the same guard rails, the changed nodes
   against the ones not yet changed.
6. **Rollback** takes the values out of every affected `NodeTuningState` at once and records
   `status.rollback.triggeredAt`; when every agent reports the originals back (fresh sample, no value of
   the experiment applied) the controller records `restoredAt` and `seconds`.

Deleting an experiment (or its policy) removes its values from every node first (finalizer
`skt.hypersurgery.dev/experiment`).

## Verdicts match a manual analysis

`internal/verdict/testdata/*.json` are 13 generated cases (clear improvement, regression, noise, traffic
swing, outliers, latency better but errors worse, symptom rising, too few windows, …). For each,
`hack/verdict-crosscheck.py` computes the verdict independently with scipy (Wilcoxon signed-rank on the log
ratio, Hodges–Lehmann estimate; one-sided Wilcoxon for errors, α = 0.025), and `TestMatchesManualAnalysis`
requires the Go verdict to equal it. Regenerate with:

```sh
python3 hack/verdict-crosscheck.py   # needs numpy and scipy
```

## Rollback ≤ 60 s

`internal/controller` envtest: a forced regression (+50% p99 on the canary) is detected in exactly 3
windows of 30 s, the values leave the spec at that moment, and the originals are confirmed back after the
agent's next pass (7.3 s in the test, bounded by the agent interval of 10 s). Time from the trigger to
restored is what `status.rollback.seconds` reports on a real cluster.

## kubectl skt

```sh
kubectl skt experiments                  # table: phase, verdict, next step
kubectl skt experiments <name>           # in full: change, canary/control, SLO comparison, rollback
kubectl skt approve <name>               # start the canary
kubectl skt approve --rollout <name>     # roll an improved change out to the pool
kubectl skt abort <name>                 # restore every node now
```

## Deploy

```sh
make controller-image                    # bin/skt-controller-image.tar (crane, no docker)
k3s ctr images import bin/skt-controller-image.tar   # or crane push to a registry
make deploy                              # CRDs, RBAC, manager in skt-operator-system
```
