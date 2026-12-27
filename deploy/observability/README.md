# Alert rules

`prometheus-alerts.yaml` is the shipped alert set for a Hippocampus deployment, in Prometheus
rule-file format. It is deployment-agnostic: point a Prometheus at it with `rule_files:`, lift its
`groups:` block into a prometheus-operator `PrometheusRule` `spec:`, or load it into Mimir/Grafana
Cloud with `mimirtool rules load`.

```yaml
# prometheus.yml
rule_files:
  - /etc/prometheus/hippocampus-alerts.yaml
```

## Getting the series there

These rules query the series names the OTLP-to-Prometheus translation produces, and there are two
ways to have them. Set `observability.prometheus.enabled` and the service serves them for scraping
directly, on a listener of its own (default `:9464/metrics`); the Kubernetes overlays under
[`deploy/k8s/`](../k8s/README.md) ship with that on and annotated. Or run an OpenTelemetry collector
with `observability.metrics.enabled` pointed at it and let its Prometheus exporter do the
translation. Either produces the same names, which is the point — nothing here assumes a collector.

The client-side components in the `hippocampus-clients` group below take the same choice as a
`--prometheus` flag, and serve `/metrics` on the `--health-port` they already listen on.

Thirty-one rules in two groups. `hippocampus` is the service itself — twenty-two rules covering what
actually goes wrong:

| Alert                                  | Fires when                                                                  | Severity |
| -------------------------------------- | --------------------------------------------------------------------------- | -------- |
| `HippocampusServerErrorRateHigh`       | >1% of RPCs return a server-fault code for 10m                              | critical |
| `HippocampusRequestLatencyHigh`        | p95 of the interactive RPCs is above 1s for 15m                             | warning  |
| `HippocampusSleepCycleFailing`         | sleep cycles have been failing for 15m                                      | critical |
| `HippocampusConsolidatorAbsent`        | no successful sleep cycle anywhere for an hour                              | critical |
| `HippocampusStoreGrowing`              | memories arrive faster than consolidation and eviction remove them, for 6h, on a store with no byte target | warning  |
| `HippocampusCapacityPressureHigh`      | capacity pressure sustained near or above the target for 30m                | warning  |
| `HippocampusStoreOverCapacity`         | used bytes above `capacityBytes` for an hour                                | warning  |
| `HippocampusRetentionNearCapacity`     | retained bytes exceed 90% of `capacityBytes` for 30m                        | critical |
| `HippocampusAncillaryStorageBloated`   | a table outside the capacity target holds >4x, and 64 MiB more than, the disk its rows need, for 6h | warning  |
| `HippocampusStoreDiskFarAboveEstimate` | the database holds >4x, and 64 MiB more than, what the store's accounting counts, for 6h | warning  |
| `HippocampusIndexBloated`              | an index over 16 MiB is spending >512 bytes on each entry it holds, for 6h  | warning  |
| `HippocampusRateLimitRejecting`        | a rate limit is refusing >1 request/second for 10m                          | warning  |
| `HippocampusSearchIndexDropping`       | index operations are being dropped for 10m                                  | warning  |
| `HippocampusSearchOutboxBacklog`       | queued index deletions exceed 10,000 for 30m                                | warning  |
| `HippocampusCallbackQueueBacklog`      | queued callback deliveries exceed 10,000 for 30m                            | warning  |
| `HippocampusCallbackDeliveriesFailing` | the callback receiver is refusing deliveries for 15m                        | warning  |
| `HippocampusCallbacksAbandoning`       | the callback queue's caps are discarding undelivered notifications          | critical |
| `HippocampusForgettingStalled`         | the decay passes are held off because forget-callbacks are undelivered      | critical |
| `HippocampusScheduledExportStale`      | no scheduled export has completed for over two intervals                    | warning  |
| `HippocampusTLSCertificateExpiring`    | the serving TLS certificate expires within 14 days, or has expired          | warning  |
| `HippocampusSearchOutboxAbandoning`    | the outbox's caps are discarding queued index deletions                     | critical |
| `HippocampusPanicsRecovered`           | a handler panicked and was recovered                                        | warning  |

`HippocampusStoreDiskFarAboveEstimate` and `HippocampusIndexBloated` are the pair that reports what
`used_bytes` deliberately cannot see. That figure is a live-row estimate on the server drivers and
has to stay one — eviction driven by a file-size measure would chase a reading that never drops
after a delete — so the estimate can be exactly right while the database is several times larger.
A store that forgets is a store whose indexes bloat, because `VACUUM` marks a B-tree page reusable
and never repacks it. The first rule says the gap has opened; the second says which index to
`REINDEX`. With `storage.indexRebuild.enabled` the consolidator rebuilds those indexes itself, and
the second rule then fires only for an index it is failing to rebuild. On MySQL and SQLite only the
first fires: MySQL reports its indexes per table rather than per index, and SQLite reports one
figure for the counted tables together — see
[index bloat on the server drivers](../../docs/operations.md#index-bloat-on-the-server-drivers).

Both carry an absolute floor — 64 MiB of disk to get back for the first, 16 MiB of index for the
second — and the floor is not a softer ratio. A ratio alone cannot tell a bloated store from one
that has drained: PostgreSQL keeps a table's pages at their largest, so a store emptied daily or
written to less than it was carries its peak against what it holds now, and its ratio is large over
a few megabytes nothing is short of. Measured on the demo, 13.2x on a 403 KB estimate and 8.9x on
835 KB, against 4.5x on 151 MB, and the last is the only one of the three that means anything.
Raising the ratio to quieten the small stores would hide the large one too.

`HippocampusAncillaryStorageBloated` asks the first rule's question of the tables outside the
capacity target, one at a time: their footprint (`hippocampus_ancillary_bytes`) against their
structural size (`hippocampus_ancillary_structural_bytes`), with the same two halves. It does not
compare them with `capacityBytes`. The forgotten log grows with how much a store forgets rather than
with how much it holds, so on a small store that forgets a lot a correctly capped log is many times
the target, and a rule reading that ratio fires for as long as the configuration stands. How large
these tables may grow is what their caps and
[the sizing guidance](../../docs/operations.md#the-capacity-target-bounds-the-memories-not-the-database)
are for.

The last six of those are the two durable queues — the search delete outbox and the callback
queue — and they come in pairs by design: a backlog rule that fires while nothing is yet lost, and
an abandoning rule that fires once the queue's caps have started discarding. The outbox's discards
are recoverable by the reconciliation sweep and the callback queue's are not, which is why one pair
escalates to critical over an index that is knowingly wrong and the other over notifications
nobody will ever receive.

`HippocampusForgettingStalled` is the callback pair's third member and the alternative to its
abandoning rule rather than an escalation of it. Under `callbacks.backlogPolicy: stall` a receiver
outage past the caps holds the decay passes instead of discarding the deliveries, so a deployment
sees one rule or the other, never both — the choice being whether a receiver outage costs
notifications (and, where the receiver holds the payloads the memories point at, orphans out there)
or costs the store its willingness to forget until the endpoint is fixed.

`hippocampus-clients` is the nine rules for the components that _dial_ a Hippocampus instance — the
[broker bridges](../../docs/eventsource.md), the [ingestor](../../docs/ingestor.md) and the
[object-storage agents](../../docs/objectstore.md), separate processes publishing their own metrics:

| Alert                                 | Fires when                                                        | Severity |
| ------------------------------------- | ----------------------------------------------------------------- | -------- |
| `HippocampusBridgeDuplicateStream`    | >80% of a bridge's messages are records the store already had     | warning  |
| `HippocampusBridgeNotConsuming`       | a bridge is publishing metrics and handling no messages at all    | warning  |
| `HippocampusBridgeWriteFailing`       | >5% of a bridge's messages fail to transform or store for 10m     | critical |
| `HippocampusClientTokenRejected`      | a client's calls are refused `Unauthenticated`/`PermissionDenied` | critical |
| `HippocampusIngestorPassStale`        | no ingestor pass has completed in 15 minutes                      | critical |
| `HippocampusIngestorRuleErrors`       | an ingestor rule is erroring rather than matching, for 15m        | warning  |
| `HippocampusObjectTapNotReinforcing`  | every object read is reinforcing a memory the store does not hold | warning  |
| `HippocampusObjectDeletionsFailing`   | the reaper cannot delete the objects behind forgotten memories    | critical |
| `HippocampusObjectDeliveriesRejected` | the reaper is answering forget-callbacks with a 5xx, for 30m      | warning  |

That group exists because of an outage. A Bluesky bridge on the public demo spent hours
re-presenting one record it could never store, at a cursor that never moved: the process was up, its
`/healthz` answered, the store kept filling from a second goroutine, and nothing was being
reinforced. The first two rules are the two shapes that failure has in metrics — a stream that is
all duplicates, or no stream at all — and the third and fourth are the ways a bridge that _is_
consuming can still be writing nothing.

Each rule carries a `summary`, a `description` saying what to do about it, and a `runbook_url` into
`docs/operations.md`.

Four properties worth knowing before you deploy them:

- **Thresholds are starting points.** The latency budget and the error ratio are whatever your SLO
  says they are; the file says so at each rule.
- **A rule for an unconfigured feature stays silent, not broken.** The capacity, retention, and
  search rules read metrics the service only publishes when the corresponding setting is on, and an
  expression over an absent metric returns nothing. The one rule that is _about_ absence
  (`HippocampusConsolidatorAbsent`, which is how the instance-lock keepalive exiting the
  consolidator becomes visible) says so in PromQL rather than relying on an alerting engine's
  no-data policy — so it behaves the same in Prometheus and in Grafana. It asks the question twice:
  `absent_over_time` covers the metric vanishing from the whole deployment, and a `count` over
  stores whose success counter has not advanced in an hour covers a consolidator that is up but
  wedged, which `absent_over_time` cannot see because the counter is still there.
- **Every expression aggregates `by (service_name)`** — `observability.serviceName`, the OTEL
  `service.name` the process reports itself under. That names the **store**, not the process:
  replicas of one store share a name and are re-aggregated into a single alert, while separate
  stores sharing one Prometheus stay separate. Give each store its own `observability.serviceName`,
  or these rules will name the wrong one. The bridge rules additionally aggregate `by (broker)` so
  one wedged bridge is not diluted by a healthy one; if you run more than one bridge of the _same_
  broker, give each its own service name (or add the `hippocampus_group` label, their
  `--metrics-group`).

  These rules used to aggregate over the whole datasource and tell you to add `by (job)` yourself.
  That advice was not taken even on this project's own public demo, which runs five independent
  stores into one collector, and the result is worse than the dilution it was described as: measured
  there, `HippocampusStoreDiskFarAboveEstimate` was computing one store's disk over a _different_
  store's estimate — a ratio belonging to neither — and `HippocampusStoreOverCapacity`, being
  `max(used) > max(capacity)`, could not fire for a small store standing behind a larger one's
  target.

- **A bridge that has _exited_ is not caught here**, and cannot be: a process that publishes nothing
  is indistinguishable from a deployment that runs no bridge at all, so `HippocampusBridgeNotConsuming`
  only fires while one is up and idle. Declare the bridge under the service's `topology.components`
  to have its `/readyz` probed instead — that is the half of this that notices a process being gone.

## The Grafana copy

`../compose/observability/alerting-rules.yaml` is the same thirty-one rules as Grafana-managed rules,
provisioned into the bundled `grafana/otel-lgtm` stack (every compose file's `observability` profile,
and `demo/run.sh`) so the demo stack alerts as well as draws. It exists as a second file only
because Grafana provisions its own rule format and cannot read a Prometheus rule file.

The PromQL and the `for:` durations are byte-identical between the two files, and
`cmd/hippocampus/alerts_test.go` fails if they drift — or if either file names a metric no
instrument in this repo declares, the integrations' included. **The tables above are held to the
rule files by the same guard**: a rule that ships without a row here, a row naming a rule that does
not ship, a severity that disagrees with the file, or a count in the prose that no longer matches,
all fail that test. This page had drifted by six rules before it was added, which is what a
documentation table that is a second copy of a table in the code does when nothing executes it.

**That guard can only check what somebody thought to check, so a second check asks Grafana
itself.** `scripts/check-grafana-alerts.sh` (the `grafana-alerts` CI job) boots the same
`grafana/otel-lgtm` image the stacks run, with this file mounted where they mount it, and fails
unless Grafana starts, holds exactly the rules the Prometheus file declares, and evaluates every one
cleanly against its empty Prometheus. It exists because 0.49.0 shipped a 41-character uid that
every test here accepted and Grafana refused (its limit is 40). A refused provisioning file does
not cost one rule: the alerting provisioner fails and takes the whole server down with it. The
image also discards Grafana's output unless `ENABLE_LOGS_GRAFANA=true`, so on a running stack that
failure is a container reporting `running` with no Grafana in it and no error anywhere. The script
sets the variable, and prints Grafana's last lines when it fails.

One consequence of the Grafana copy is worth knowing before writing a rule: each of its rules is an
instant query thresholded at `gt 0`, so **an expression must return a positive number while it
should be firing**. A rule whose firing value is zero is correct in Prometheus and silent in
Grafana, which is why `HippocampusBridgeNotConsuming` is written as `count(… == 0) > 0` rather than
the plain `… == 0` it wants to be.

No contact point or notification policy is provisioned in either file: where alerts should be
delivered is deployment-specific. In the demo stack, firing rules are visible in Grafana under
**Alerting → Alert rules**.
