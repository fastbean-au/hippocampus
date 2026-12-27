# Memory consolidation

How Hippocampus decides what to forget: the value model, the six deletion algorithms, the two
forgetting modes, the byte-capacity target, checkpoint-triggered eviction, and summarisation. For the knobs that
drive these, see [Configurability](configuration.md); for operational tuning, the
[Operations guide](operations.md).

The tables below describe what the algorithms do in general. To see what they would do to **your**
store under **your** configuration, ask it: `hippo sleep --dry-run` reports what the next cycle
would forget, and deletes nothing — see
[Previewing what would be forgotten](operations.md#previewing-what-would-be-forgotten). To ask the
same question of one memory — its computed value, how far it is from the threshold, and the curve it
is riding down — use `hippo memory explain`, or the console's Decay tab; see
[Where a memory stands](operations.md#where-a-memory-stands). Both of those speak only about
memories that are still here; to keep a record of the ones that are not, turn on the optional
[forgotten log](operations.md#what-was-forgotten--the-forgotten-log).

Memory consolidation is done through a process that runs regularly at a configured frequency, and which can also be run manually. Through this process when all of an event's memories are deleted, the event will be deleted. Events that have no memories age out independently under the same decay rules: an event's value is its own significance plus its weighted relationship significance, and its age is measured from the most recent of its start and end times. Memories without an associated event can be given a default event significance equivalence, this can either be an explicit value or set at the value for a specified percentile of the existing events.

Two kinds of empty event are swept rather than valued. An event the decay
machinery itself emptied is deleted on the next cycle whatever its own value: the store already
deletes an event as a pass takes its last memory, whatever that event is worth, so an empty event
still carrying the `memories_consolidated` flag is a deletion that was decided and did not happen —
its final memory left by a route that does not cascade (a client delete), or the cascade failed and
flagged the event instead. Nothing else would revisit it, since an event with no memories can never
enter an eviction pass again. And under [capacity target only](#forgetting-modes) every event holding
no memories is swept, because value-based consolidation is switched off there and an empty event
would otherwise never be deleted at all. Both are subject to `consolidation.minimumRetentionInDays`,
which overrides them exactly as it overrides the capacity target.

The flag means one thing: a cycle deleted at least one of that event's memories. Releases up to and
including 0.51.1 set it on **every** event the evented pass scanned that it did not delete, so a
store that ran a cycle on one of those releases carries it on almost every event that held a memory
at the time — and an event carrying it is swept as soon as its memories leave by another route,
whatever it is worth. Nothing ever clears it. After upgrading to a release with the fix, clear the
flag on every event that still holds memories, with the service stopped:

```sql
UPDATE events SET memories_consolidated = FALSE
WHERE memories_consolidated = TRUE
  AND EXISTS (SELECT 1 FROM memories WHERE memories.event_id = events.id);
```

The statement is the same on SQLite, PostgreSQL and MySQL (on SQLite, run it with `sqlite3` against
`hippocampus.db` in `storage.directory`). Run it only **after** upgrading: an older release flags
every event again on its next cycle. It cannot tell a spurious flag from a genuine one, so an event
that really did lose some of its memories loses the flag too — which errs towards keeping data: if
its remaining memories decay, the cycle that takes the last of them deletes the event then, and if a
client removes them, the event is judged on its own value instead. An event that is already empty
keeps its flag and is swept on the next cycle, as before.

The frequency is set by `sleep.periodSeconds`, which defaults to `3600` (hourly) — an instance
started on the built-in defaults forgets on that schedule, against a default `deletionThreshold` of
`10`. Setting it to `0` (or any non-positive value) disables the automatic timed cycle entirely: the service then only consolidates when the manual `Sleep` RPC is called, or when the WAL trigger fires (see [Checkpoint-triggered eviction](#checkpoint-triggered-eviction)). This suits an instance that should not forget on its own — for example one used purely for import/archival, or one whose sleep cadence is driven externally.

`consolidation.enabled` (default `true`) is a coarser switch: set it to `false` and the instance runs **no** sleep cycle at all — no timed cycle, no WAL trigger, and the manual `Sleep` RPC is rejected with `FailedPrecondition`. This is the read/write-replica half of [horizontal scaling](operations.md#deployment-model-one-consolidating-instance-per-store): several instances share one PostgreSQL/MySQL database, exactly one runs with `consolidation.enabled: true` (and holds the single-consolidator lock), and the rest run with it `false` to serve reads and writes without ever consolidating.

## Percentile

A memory with no event still needs an event significance to be valued, so one is supplied. Two keys
decide it, and the second overrides the first:

| Key                                                | Default | Meaning                                                                                                                                                     |
| -------------------------------------------------- | ------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `consolidation.defaultEventSignificanceValue`      | `0`     | A fixed significance standing in for the event an event-less memory does not have.                                                                          |
| `consolidation.defaultEventSignificancePercentile` | `0`     | When non-zero (0–100), the value is instead recomputed each sleep cycle as this percentile of the existing event significances, overriding the fixed value. |

The percentile should not be used initially as it requires there to be a collection of events to calculate a value, and, a larger number of events for that value to be meaningful. This value will be calculated at the beginning of every sleep cycle, and may be different every time a sleep cycle is run. While the store has no events the percentile cannot be calculated and the sleep cycle retains the current value (the configured fixed value, or the last successfully calculated percentile).

## Consolidation algorithms

Where the significances are properties of the event (or a default value which is configurable) and memory, the `age` is a property of the memory. Age is counted in **age units**, each
`consolidation.unitsOfAgeInDays` days long (default `1`; it must be greater than 0) — so the same
curve forgets over hours with a small unit, which is how the demo compresses days into minutes, or
over years with a large one. Both the values of `threshold` (`consolidation.deletionThreshold`) and `a` (`consolidation.aggressiveness`) are configurable. The choice of which algorithm to apply (`consolidation.method`, 1–6) is also configurable.

The six methods cover the shapes most use cases reach for: a power law (1) that matches published human-forgetting-curve research; two constant-rate linear decays (2, 3), kept for backwards compatibility, that forget in fixed amounts per age unit; a true exponential half-life decay (4), the standard recency-weighting curve for caches, feeds, and recommendation scoring; a logarithmic long-tail decay (5) for archival or audit-log stores that want to keep nearly everything; and a sigmoid "consolidation window" decay (6) that holds a memory near full value until a configured age, then lets it go quickly — closest in spirit to the biological process the service is named for.

`consolidation.minimumAgeInDays` (default `0`) defers all of this: a memory or event younger than
that many whole days, measured on the same decay clock as `age`, is never judged by value. It is a
deferral and not a guarantee — capacity eviction ignores it. The hard floor that eviction honours
too is [minimum retention](#minimum-retention).

### Links

Memories can be linked to other memories, and events to other events, each link carrying its own
significance (the `LinkMemories`/`LinkEvents` RPCs; see the [API reference](api.md#routes)). A **link raises the effective significance
of both of its ends**, so an item that is well connected decays more slowly — the associative half
of the model the service is named for.

The contribution is damped rather than summed. For an item whose links total $Significance_l$:

$$Contribution_l = w \times \ln(1 + Significance_l)$$

where $w$ is `consolidation.linkSignificanceWeight` (0 disables it entirely). A memory's value gets
**two** such terms, damped separately: one for its own links and one for its event's. An event's own
value gets one.

The damping is the point. Validation admits at most 128 links of up to 1,000,000 significance each,
so a naive sum could reach 1.28×10⁸ and swamp every other term — making a well-connected memory
effectively unforgettable and defeating the capacity bound that eviction exists to hold. Under
$\ln(1+x)$ that worst case is about 18.7 before weighting: the second link matters, the hundredth
barely registers. Being connected raises an item's standing; it cannot buy immortality.

| Total link significance | Contribution at $w = 1$ |
| ----------------------- | ----------------------- |
| 0                       | 0                       |
| 10                      | 2.4                     |
| 100                     | 4.6                     |
| 1,000                   | 6.9                     |
| 10,000                  | 9.2                     |
| 128,000,000 (the cap)   | 18.7                    |

> **Upgrading:** this replaces the linear `consolidation.relationshipSignificanceWeight`
> contribution, which applied to event relationships only. Both the key name and the maths changed,
> so **an existing configured weight must be re-tuned** — at the old weight the contribution is now
> orders of magnitude smaller. `ExplainConsolidation` reports each memory's link significance and
> its damped contribution side by side, which is the quickest way to pick a new value.

### Recall and capacity pressure

Recalling a memory (the `RecallMemories` RPC) reinforces it in two ways: the memory's decay clock
resets, so `age` is measured from the most recent recall rather than from creation; and each
recall adds `consolidation.recallSignificanceWeight` ($w_c$, applied to the recall count $c$) to
the memory's effective significance. A weight of 0 disables the significance boost (the decay
reset still applies).

Forgetting also becomes more aggressive as the store fills. At the start of each sleep cycle
utilisation is measured on three axes — the memory count against `consolidation.capacityMemories`,
the store's used bytes against `consolidation.capacityBytes`, and the external payload its memories
point at against `consolidation.capacityExternalBytes` (0 disables any axis; row count alone is a
poor proxy for storage when bodies range from bytes to hundreds of kilobytes, and this store's own
footprint is a poor proxy for a payload held somewhere else) — and the deletion threshold is
multiplied by a pressure factor driven by whichever axis is fullest:

$$ pressure = 1 + max \left( { count \over capacity_{count} }, { bytes \over capacity_{bytes} }, { external \over capacity_{external} } \right) ^ p $$

The exponent $p$ (`consolidation.capacityPressureExponent`) controls how sharply pressure ramps
up: with a high exponent the pressure is negligible until the store approaches capacity, reaches
double the configured threshold at capacity, and keeps growing if the store overfills.

### The six methods

In each equation below the numerator is:

$$ S = Significance_e + Significance_m + w \cdot Significance_r + w_c \cdot c $$

$$ threshold \gt { S \over age ^ a } $$ (1)

| Threshold | Significance | Aggressiveness | Lifetime                                  |
| --------- | ------------ | -------------- | ----------------------------------------- |
| 1,000     | 1,000,000    | 0.1            | 1,000,000,000,000,000,000,000,000,000,000 |
| 1,000     | 100,000      | 0.1            | 100,000,000,000,000,000,000               |
| 1,000     | 1,000,000    | 0.2            | 1,000,000,000,000,000                     |
| 1,000     | 100,000      | 0.2            | 10,000,000,000                            |
| 1,000     | 1,000,000    | 0.5            | 1,000,000                                 |
| 1,000     | 100,000      | 0.5            | 10,000                                    |
| 1,000     | 1,000        | 1.0            | 1,000                                     |
| 1,000     | 2,000        | 1.0            | 1                                         |
| 1,000     | 5,000        | 1.0            | 5                                         |
| 1,000     | 10,000       | 1.0            | 10                                        |
| 1,000     | 20,000       | 1.0            | 20                                        |
| 1,000     | 50,000       | 1.0            | 50                                        |
| 1,000     | 100,000      | 1.0            | 100                                       |
| 1,000     | 1,000,000    | 1.0            | 1,000                                     |
| 1,000     | 100,000      | 1.2            | 47                                        |
| 1,000     | 1,000,000    | 1.2            | 317                                       |
| 1,000     | 100,000      | 1.5            | 22                                        |
| 1,000     | 1,000,000    | 1.5            | 100                                       |
| 1,000     | 100,000      | 2.0            | 10                                        |
| 1,000     | 1,000,000    | 2.0            | 32                                        |

$$ threshold \gt { S \over \left( age * e ^ a \right) } $$ (2)

| Threshold | Significance | Aggressiveness | Lifetime |
| --------- | ------------ | -------------- | -------- |
| 1,000     | 1,000,000    | 0.1            | 905      |
| 1,000     | 100,000      | 0.1            | 91       |
| 1,000     | 1,000,000    | 0.2            | 819      |
| 1,000     | 100,000      | 0.2            | 82       |
| 1,000     | 1,000,000    | 0.5            | 607      |
| 1,000     | 100,000      | 0.5            | 61       |
| 1,000     | 1,000        | 1.0            | 1        |
| 1,000     | 2,000        | 1.0            | 1        |
| 1,000     | 5,000        | 1.0            | 2        |
| 1,000     | 10,000       | 1.0            | 4        |
| 1,000     | 20,000       | 1.0            | 8        |
| 1,000     | 50,000       | 1.0            | 19       |
| 1,000     | 100,000      | 1.0            | 37       |
| 1,000     | 1,000,000    | 1.0            | 368      |
| 1,000     | 100,000      | 1.2            | 31       |
| 1,000     | 1,000,000    | 1.2            | 302      |
| 1,000     | 100,000      | 1.5            | 23       |
| 1,000     | 1,000,000    | 1.5            | 224      |
| 1,000     | 100,000      | 2.0            | 14       |
| 1,000     | 1,000,000    | 2.0            | 136      |

$$ threshold \gt { S \over age * \left( 1 + \log a \right) } $$ (3)

| Threshold | Significance | Aggressiveness | Lifetime |
| --------- | ------------ | -------------- | -------- |
| 1,000     | 1,000,000    | 0.1            | 0        |
| 1,000     | 100,000      | 0.1            | 0        |
| 1,000     | 1,000,000    | 0.2            | 0        |
| 1,000     | 100,000      | 0.2            | 0        |
| 1,000     | 1,000,000    | 0.5            | 3,260    |
| 1,000     | 100,000      | 0.5            | 326      |
| 1,000     | 1,000        | 1.0            | 1        |
| 1,000     | 2,000        | 1.0            | 2        |
| 1,000     | 5,000        | 1.0            | 5        |
| 1,000     | 10,000       | 1.0            | 10       |
| 1,000     | 20,000       | 1.0            | 20       |
| 1,000     | 50,000       | 1.0            | 50       |
| 1,000     | 100,000      | 1.0            | 100      |
| 1,000     | 1,000,000    | 1.0            | 1,000    |
| 1,000     | 100,000      | 1.2            | 85       |
| 1,000     | 1,000,000    | 1.2            | 846      |
| 1,000     | 100,000      | 1.5            | 72       |
| 1,000     | 1,000,000    | 1.5            | 712      |
| 1,000     | 100,000      | 2.0            | 60       |
| 1,000     | 1,000,000    | 2.0            | 591      |

Method 3's `1 + \log a` factor goes non-positive for any aggressiveness at or below `1/e`
(≈ 0.368) — the `0.1` and `0.2` rows above, whose "lifetime" is really "never forgotten". Because
that would silently disable value-based consolidation entirely, startup validation rejects a
method-3 aggressiveness at or below `1/e`; pick a larger value or a different method.

$$ threshold \gt { S \over e ^ {age \cdot a} } $$ (4)

Unlike methods 2 and 3, which are linear in age despite their names suggesting otherwise, method
4 is genuinely exponential: a constant _relative_ decay rate, so the value halves every
$ \ln(2) / a $ age units regardless of how old the memory already is. It is the curve most
recency-scoring systems mean by "decay."

| Threshold | Significance | Aggressiveness | Lifetime |
| --------- | ------------ | -------------- | -------- |
| 1,000     | 1,000,000    | 0.1            | 69       |
| 1,000     | 100,000      | 0.1            | 46       |
| 1,000     | 1,000,000    | 0.2            | 35       |
| 1,000     | 100,000      | 0.2            | 23       |
| 1,000     | 1,000,000    | 0.5            | 14       |
| 1,000     | 100,000      | 0.5            | 9        |
| 1,000     | 1,000        | 1.0            | 0        |
| 1,000     | 2,000        | 1.0            | 1        |
| 1,000     | 5,000        | 1.0            | 2        |
| 1,000     | 10,000       | 1.0            | 2        |
| 1,000     | 20,000       | 1.0            | 3        |
| 1,000     | 50,000       | 1.0            | 4        |
| 1,000     | 100,000      | 1.0            | 5        |
| 1,000     | 1,000,000    | 1.0            | 7        |
| 1,000     | 100,000      | 1.2            | 4        |
| 1,000     | 1,000,000    | 1.2            | 6        |
| 1,000     | 100,000      | 1.5            | 3        |
| 1,000     | 1,000,000    | 1.5            | 5        |
| 1,000     | 100,000      | 2.0            | 2        |
| 1,000     | 1,000,000    | 2.0            | 3        |

$$ threshold \gt { S \over a \cdot \ln(age + e) } $$ (5)

Method 5 forgets in proportion to the _logarithm_ of age, so even very old memories retain a
sliver of value and lifetimes grow astronomically with significance — the long-tail archival
option, for stores that want to keep almost everything except the least significant, oldest
items. `age + e` (Euler's number) keeps the logarithm's argument, and so its value, always
$ \geq 1 $ without needing to special-case `age = 0`.

| Threshold | Significance | Aggressiveness | Lifetime            |
| --------- | ------------ | -------------- | ------------------- |
| 1,000     | 1,000,000    | 0.1            | practically eternal |
| 1,000     | 100,000      | 0.1            | practically eternal |
| 1,000     | 1,000,000    | 0.2            | practically eternal |
| 1,000     | 100,000      | 0.2            | 1.4 × 10^217        |
| 1,000     | 1,000,000    | 0.5            | practically eternal |
| 1,000     | 100,000      | 0.5            | 7.2 × 10^86         |
| 1,000     | 1,000        | 1.0            | 0                   |
| 1,000     | 2,000        | 1.0            | 5                   |
| 1,000     | 5,000        | 1.0            | 146                 |
| 1,000     | 10,000       | 1.0            | 22,024              |
| 1,000     | 20,000       | 1.0            | 485,165,193         |
| 1,000     | 50,000       | 1.0            | 5.2 × 10^21         |
| 1,000     | 100,000      | 1.0            | 2.7 × 10^43         |
| 1,000     | 1,000,000    | 1.0            | practically eternal |
| 1,000     | 100,000      | 1.2            | 1.6 × 10^36         |
| 1,000     | 1,000,000    | 1.2            | practically eternal |
| 1,000     | 100,000      | 1.5            | 9.0 × 10^28         |
| 1,000     | 1,000,000    | 1.5            | 3.4 × 10^289        |
| 1,000     | 100,000      | 2.0            | 5.2 × 10^21         |
| 1,000     | 1,000,000    | 2.0            | 1.4 × 10^217        |

At `aggressiveness` and age scales this large the exact figure stops being meaningful; the table
keeps them to make the shape of the curve — barely decaying at all across the range where the
other five methods have long since consolidated everything — visible. "practically eternal"
marks rows where $ S / (threshold \cdot a) $ is large enough that $ e ^ {\, S / (threshold \cdot
a)} $ itself overflows a 64-bit float (beyond roughly $ e^{709} $), well before the lifetime
figure would even need representing.

$$ threshold \gt { S \over 1 + e ^ {\, k \left( age / a - 1 \right)} } $$ (6)

Method 6 is a sigmoid: `aggressiveness` sets the age-unit midpoint of the curve rather than a
rate, and a fixed steepness $ k = 5 $ (`sigmoidSteepness` in `sleep.go`) shapes the transition so
it is self-similar regardless of the midpoint's scale — roughly 99% of significance survives a
full window before the midpoint, and roughly 1% remains a full window after it. It models a
memory that is fragile for a while (the "consolidation window") and, once past it, comparatively
durable — the closest of the six to the biological process the service's name refers to.

| Threshold | Significance | Aggressiveness | Lifetime |
| --------- | ------------ | -------------- | -------- |
| 1,000     | 1,000,000    | 0.1            | 0        |
| 1,000     | 100,000      | 0.1            | 0        |
| 1,000     | 1,000,000    | 0.2            | 0        |
| 1,000     | 100,000      | 0.2            | 0        |
| 1,000     | 1,000,000    | 0.5            | 1        |
| 1,000     | 100,000      | 0.5            | 1        |
| 1,000     | 1,000        | 1.0            | 0        |
| 1,000     | 2,000        | 1.0            | 1        |
| 1,000     | 5,000        | 1.0            | 1        |
| 1,000     | 10,000       | 1.0            | 1        |
| 1,000     | 20,000       | 1.0            | 2        |
| 1,000     | 50,000       | 1.0            | 2        |
| 1,000     | 100,000      | 1.0            | 2        |
| 1,000     | 1,000,000    | 1.0            | 2        |
| 1,000     | 100,000      | 1.2            | 2        |
| 1,000     | 1,000,000    | 1.2            | 3        |
| 1,000     | 100,000      | 1.5            | 3        |
| 1,000     | 1,000,000    | 1.5            | 4        |
| 1,000     | 100,000      | 2.0            | 4        |
| 1,000     | 1,000,000    | 2.0            | 5        |

Because the curve is smooth rather than a hard cutoff, memories on the same side of the window
still rank meaningfully against each other for capacity eviction (see
[Capacity target](#capacity-target)) — nothing ties at exactly the same value the way a true
step function would.

### Spreading activation

`consolidation.linkRecallPropagation` (0, off, by default) makes a recall reach one hop further. When
a memory is recalled, its direct neighbours have their decay clocks moved part of the way toward
"just recalled", by this fraction. At 0.25 a neighbour last recalled eight days ago is treated as
recalled six days ago. Links carry associative weight through significance, and this is what lets
them carry it through use as well: recalling something keeps what it is connected to a little more
current.

Three things bound it:

- **One hop only.** A neighbour's neighbours are not touched, so a recall cannot sweep through a
  densely linked store.
- **The clock only, never `recall_count`.** A neighbour's effective significance is not raised, and
  it never looks more used than it was.
- **Only a reinforcing recall spreads.** A read that deliberately does not reset the caller's own
  decay clock (a reader under `auth.readerRecallReinforces: false`, or a non-reinforcing search)
  resets nobody else's either.

Values above 1 are clamped to 1, which would treat a neighbour as recalled as recently as the memory
itself; the sensible settings are small. It is applied best-effort, after the recall has succeeded,
so a failure here never fails the recall.

## Choosing significance values

Every one of the six methods has the same shape — significance divided by some function of age:

$$ value = { S \over g(age) } $$

That single fact decides how significance numbers should be chosen, and it is not obvious from the
formulas. Comparing two memories compares $ S_1 / g(age_1) $ against $ S_2 / g(age_2) $, which is a
comparison of **ratios**. Significance is therefore meaningful only in proportion: what separates two
memories is how many times larger one significance is than the other, never how many units apart
they are.

Four consequences follow, and each one is a way to get this wrong.

### Spread values by ratio, not evenly

A four-tier scheme of 1,000 / 2,000 / 3,000 / 4,000 is not four evenly separated tiers. The step from
1,000 to 2,000 doubles the significance; the step from 3,000 to 4,000 raises it by a third. In the
store's eyes the first gap is more than twice the second, so the top tiers are the ones it can least
tell apart — the opposite of what a tier scheme is usually for.

For four tiers the store sees as evenly separated, use a geometric progression:

| Intent    | Even spacing (wrong) | Geometric spacing |
| --------- | -------------------- | ----------------- |
| routine   | 1,000                | 1,000             |
| notable   | 2,000                | 3,000             |
| important | 3,000                | 10,000            |
| critical  | 4,000                | 30,000            |

The same applies to `SignificancePlacement` (`ABOVE`/`BELOW`/`BETWEEN`): the server opens a numeric
gap between neighbours, and a gap that is generous low on the scale is negligible high on it.

### The span you use sets how far significance can outweigh age

What decides whether a significant-but-old memory outranks a trivial-but-fresh one is the **ratio
between the largest and smallest significance in the store**, not the magnitude of the numbers. A
store using 1 to 100 has a hundredfold span; one using 1,000 to 30,000 has a thirtyfold span, and so
lets significance override _less_ age despite the larger-looking figures.

Pick the span first — how much age should the most significant memory be able to outlive? — and
then choose numbers that realise it.

### The additive terms are in significance units, so they scale with your choice

Effective significance is a sum before it is a numerator:

$$ S = S_{event} + S_{memory} + w \times \ln(1 + L_{event}) + w \times \ln(1 + L_{memory}) + w_c \times c $$

The event's significance, both damped link contributions ($w$ is
`consolidation.linkSignificanceWeight`), and the recall boost ($w_c$ is
`consolidation.recallSignificanceWeight`, $c$ the recall count) are all **added in the same units as
the memory's own significance**. So the scale chosen above decides how much links and recall
reinforcement matter at all:

| At the default weights                | On a 1–100 scale          | On a 1,000–30,000 scale      |
| ------------------------------------- | ------------------------- | ---------------------------- |
| a link total of 10,000 adds ($w = 1$) | 9.2 — about 9% of the top | 9.2 — about 0.03% of the top |
| 20 recalls add ($w_c = 1$)            | 20 — a fifth of the top   | 20 — about 0.07% of the top  |

On the small scale, links and recall dominate; on the large one they are rounding error. Neither is
wrong, but the weights have to be chosen **relative to the significance scale**, and the shipped
defaults of 1.0 assume nothing about it. `ExplainConsolidation` reports `significance` and
`effective_significance` side by side, which is the quickest way to see what each term is actually
contributing.

### The deletion threshold moves with the scale

`consolidation.deletionThreshold` is compared against the value, so it is in significance-over-age
units. Multiply every significance in the store by ten and every value scales by ten, so the same
threshold now consolidates a tenth as readily. **Rescaling significance means rescaling the threshold
by the same factor**, or the point at which things are forgotten moves without anyone having changed
it.

Capacity eviction is the exception: it only ranks candidates against each other and never against the
threshold, so it is unaffected by a uniform rescale (see [Capacity target](#capacity-target)).

> **This is worth more than the choice of decay curve.** A store spreading significance evenly and
> leaving both weights at their defaults on a wide scale gives up several points of retention against
> the identical store configured as above — a larger difference than any method or `aggressiveness`
> setting produced. Measured in [Retention quality](retention.md#configuration-matters-more-than-the-algorithm).

## What a sleep cycle reads

Everything above describes the value model. What it _costs_ to apply is a question about the shape
of a `memories` row rather than about the maths: the decay inputs are kept deliberately apart from
the payload, so a cycle that evaluates every memory in the store never touches the memories
themselves.

```mermaid
flowchart LR
  subgraph memories["One memories row"]
    direction TB
    inputs["Decay inputs — the covering index<br/>event_id · timestamp · significance_level_id<br/>time_recalled · recall_count · link_significance<br/>external_bytes"]
    flags["Flags and labels<br/>group_name · is_binary · is_summary · is_compressed · body_key_id"]
    accounting["Accounting<br/>indexed_bytes"]
    payload["Payload<br/>body (gzipped, optionally sealed) · metadata"]
  end

  C["Consolidation passes<br/>every row, every cycle"] --> inputs
  E["Eviction pass<br/>every row, when over capacity"] --> inputs
  E -.->|"length() only"| payload
  E --> accounting
  R["Client reads<br/>GetMemories · RecallMemories · SearchMemories"] --> inputs
  R --> flags
  R --> payload
```

| Column                  | Band        | Covering index |
| ----------------------- | ----------- | -------------- |
| `id`                    | key         | primary key    |
| `event_id`              | decay input | yes            |
| `timestamp`             | decay input | yes            |
| `significance_level_id` | decay input | yes            |
| `time_recalled`         | decay input | yes            |
| `recall_count`          | decay input | yes            |
| `link_significance`     | decay input | yes            |
| `external_bytes`        | decay input | yes            |
| `group_name`            | label       | no             |
| `is_binary`             | flag        | no             |
| `is_summary`            | flag        | no             |
| `is_compressed`         | flag        | no             |
| `body_key_id`           | flag        | no             |
| `indexed_bytes`         | accounting  | no             |
| `body`                  | payload     | no             |
| `metadata`              | payload     | no             |

**The scans stay in the index.** The two consolidation passes over memories select six of those
columns plus the id, and `idx_memories_consolidation_v3` carries all seven, so a pass over the whole
store walks index entries and never visits a memory row. (The pass covering memories that _do_ have
an event joins `events` for the event's half of the value, but takes nothing further from the
memory itself.) That is why the cost of a cycle tracks the _number_ of memories and not their
size: a store of 64 KB bodies scans no more slowly than one of 200-byte bodies. It is
pinned by benchmark rather than by intention — a regression in `db/bench_test.go`'s scan benchmarks
is how a scan that had started reading bodies would announce itself.

**`indexed_bytes` is there so eviction need not read a body to size one.** It records how much of
this memory's plain text the [content index](configuration.md#content-search) holds — nothing for a
binary memory, which is never indexed — and it exists because that figure cannot be recovered later:
the stored body may be compressed, while the index was fed the body before compression. Measured, a
content index is the same size whether the bodies beside it were compressed or not, so an estimate
scaled off the stored length under-counts it by whatever compression saved. A row written before the
column existed has none, and the estimate falls back to its stored length there — exact for an
uncompressed row, and low for a compressed one.

**`significance_level_id` is an id, not a value.** Significance is stored indirectly, as a row in
the shared `significance_levels` registry, so that a client can rank a new item _between_ two
existing values without rewriting the (potentially millions of) item rows that already reference
them. Reading a rank would therefore mean a join per row — so instead each pass loads the registry
once, which is cheap because it holds one row per _distinct_ significance rather than one per
memory, and translates ids to ranks in Go. The join never happens and the index stays covering.

That registry is itself subject to forgetting, since it would otherwise be the one table growing
with the store's history rather than its contents — see
[the registry forgets too](api.md#the-registry-forgets-too).

**`external_bytes` is in the index although no per-row decision reads it.** It is the size of the
payload a memory _points at_ in another system (see
[the external capacity axis](#the-external-capacity-axis)), and it participates in
forgetting as an aggregate rather than per row: one `SUM(external_bytes)` over the whole table per
cycle, feeding the third capacity-pressure utilisation, plus eviction's second accumulator. On the
embedded dialect a row is stored inline, so summing that column off the base table would read every
page holding a **body** — exactly the cost this index exists to avoid — once per cycle, forever. In
the index the sum is an index-only scan. Where nothing sets it the column is 0 on every row and the
sum is never taken at all, because the service only measures the axis when a target is configured.

**`link_significance` is denormalised on purpose.** It is the summed significance of a memory's
links, maintained in the row — and in the index — by the link graph, and it is the only reason a
scan can price a memory's connectedness without joining `memory_links`. It is _recomputed_ for
exactly the ids whose links changed rather than adjusted by deltas: one statement, self-correcting,
and one place where every mutation funnels through. Adding it to the index cost about 5 % on the
loose-memory scan, which is the trade being made — see [the link graph](performance.md#the-link-graph).

**Eviction is the one pass that leaves the index**, because ranking by value is not sufficient
there: it also needs the bytes each deletion would free — on both axes — and it joins `events` for
the event's half of the value. Even so it reads `length(body)` and the metadata's byte length, never the content —
SQLite serves `length()` from the record header. The dry run
([`PreviewConsolidation`](operations.md#previewing-what-would-be-forgotten)) does the same, and
returns no bodies at all.

**`group_name` is deliberately absent from the index**, and that has a visible consequence: a
[forgotten-log](operations.md#what-was-forgotten--the-forgotten-log) entry records the memory's
group, but the scan that decided to delete it never read that column, so the tombstone is captured
by a separate primary-key lookup over the rows a batch is about to delete rather than by widening
the scan. It is also why [group scoping](configuration.md#group-scoping) is applied on the RPC path
and never by the sleep cycle: a consolidation pass that skipped a group would simply never forget
it.

**The payload band is what the capacity target counts, and it is stored compressed.** `UsedBytes`
measures the _stored_ size of `body` and `metadata`, which is what makes
[body compression](performance.md#body-compression) translate into retention rather than merely
into a smaller file: the same `capacityBytes` holds proportionally more memories, short of the
ratio itself because the estimate also charges a flat per-row allowance that does not compress.
What else it counts, and what it deliberately does not, is set out once in
[What counts toward `capacityBytes`](#what-counts-toward-capacitybytes).

The schema itself is written once, for all three dialects, in `coreSchemaStatements`
(`db/dialect.go`); each driver's `initSchema`/`initPostgresSchema`/`initMySQLSchema` issues it and
then applies the shared column migrations beside it. The table above is a second copy of it, held to
the real one — column for column, and index membership included — by
`TestDocumentedRowMatchesTheSchema` in `db/schemadocs_test.go`.

## Forgetting modes

Everything above describes one value model, but it can be configured to run in any of three modes,
and the choice between them is the most consequential one in this file. All three forget. They differ
in what decides _when_.

**Decay-only** — `consolidation.capacityBytes` and `consolidation.capacityMemories` both `0` (the
mechanism disabled on both axes). Forgetting is driven by the value threshold alone: a memory's
lifetime is a function of its own effective significance and the configuration, and of nothing else.
The store's size is an emergent property rather than a setting.

**Decay with a capacity target** — either capacity key positive. How full the store is feeds back
into the deletion threshold, and a byte target additionally evicts once the target is crossed (see
[Capacity target](#capacity-target)).

**Capacity target only** — `consolidation.capacityBytes` positive and
`consolidation.deletionThreshold` at or below `0`. Value-based consolidation is switched off, and
eviction is the only thing that forgets: nothing is deleted while the store is under its target, and
once it crosses, the lowest-value memories go until it is back at the floor. A memory is kept for
exactly as long as the store has room for it. This is the closed-loop end taken to its limit, and it
is the mode to choose when the store is a fixed-size buffer of the most valuable recent material
rather than a set of records with individual lifetimes — the value function still decides _which_
memories go, it just no longer decides _when_ anything goes.

Note that `consolidation.capacityMemories` cannot stand in for `capacityBytes` here: a row capacity
only scales the pressure that scales the threshold, and scaling a non-positive threshold leaves it
non-positive, so that pairing forgets nothing. Startup refuses it for that reason.

The distinction is open-loop against closed-loop, and it is a genuine trade rather than a default
and a deviation from it. The service resolves which of the three is in force at startup and logs it,
so the choice is a declaration rather than an absence.

### Decay-only is the predictable one

Under decay-only every memory has a finite, deterministic lifetime that depends only on its
effective significance. For method 1 (the default), value $S / age ^ a$ crosses the threshold at

$$ L(S) = \left( { S \over threshold } \right) ^ { 1 \over a } \text{ age units} $$

That number is knowable before the memory is written, is the same today as it will be in a year, and
is unaffected by what anybody else stores. It is what makes `days_until_forgotten` (from
`hippo memory explain`, or the console's Decay tab) a prediction rather than an estimate.

A capacity target buys reactivity by giving that up. Under pressure the effective threshold moves
with the store's fullness, so how long _your_ data survives becomes a function of the aggregate write
rate — a busy hour elsewhere shortens it. For a store whose contract with its clients is "significant
things persist", open-loop is the more honest of the two.

The predictability is also what lets a decay-only deployment be sized in advance. At equilibrium the
store holds, for each significance band, the memories written into it during one lifetime of that
band:

$$ size \approx \sum_{bands} arrivals_{band} \times L(S_{band}) $$

The lifetime tables under [Consolidation algorithms](#consolidation-algorithms) give $L$ for every
method across a range of settings; `hippo memory explain` gives it for a memory that actually exists,
and is the authority, because it bisects the configured curve rather than assuming method 1's closed
form.

### What decay-only does not bound

Two things have no ceiling, both deliberately:

- **Recall reinforcement.** Every recall resets the decay clock _and_ adds
  `consolidation.recallSignificanceWeight` to effective significance, so an actively recalled working
  set never ages out. Nothing bounds it — that is what reinforcement is for — but it means the
  store's floor is the size of whatever is genuinely in use.
- **Very durable memories.** High significance against a low `consolidation.aggressiveness` produces
  lifetimes with no practical end: the tables above reach $10^{30}$ age units at significance
  1,000,000 and an aggressiveness of 0.1. Such a memory is permanent in every sense that matters.

So "bounded at equilibrium" assumes a roughly stationary arrival rate and a bounded significance
distribution. **Decay-only has no transient control**: a burst is absorbed at full size and stays
until it ages out on its own schedule. Where the disk is a hard constraint rather than a budget, that
is the reason to set a capacity target.

### Watch size, not pressure

The two modes want watching differently, and the instrument that matters in one is the constant in
the other.

A capacity-bounded store's size is pinned by construction, so `hippocampus.capacity_pressure` is the
interesting series — it says how hard the store is working to stay inside its target. In decay-only
that series is flat at exactly 1.0 by construction and says nothing, while the store's size, being
the output of the loop, is the number that tells you whether the configuration is in equilibrium with
the write rate. `hippocampus.used_bytes` is published in both modes for that reason, and
`hippo memory explain` reports `used_bytes` and `memory_count` alongside whatever memories it was
asked about.

The question a decay-only deployment is really asking is whether it is keeping up, and that is a
comparison of rates rather than a level:

```promql
(
  sum by (service_name) (rate(hippocampus_memories_stored_total[1h]))
    > sum by (service_name) (
        rate(hippocampus_memories_consolidated_total[1h])
          or rate(hippocampus_memories_evicted_total[1h])
      )
)
unless on (service_name) hippocampus_capacity_bytes
```

Each side is summed because the three counters carry different attribute sets, and a bare vector
match between them would silently never fire. The forgetting side is `or` rather than `+` because a
store that has never evicted publishes no evicted series, and `+` would drop it from the comparison.
The `unless` removes every store with a byte target: `hippocampus_capacity_bytes` is published only
when one is set, and such a store grows by design until it reaches it, so the comparison is true for
hours after every start and says nothing that needs doing. `HippocampusStoreGrowing` ships with
exactly that expression.

Sustained, that says the decay settings do not forget as fast as the store is being written to, and
the store will grow until they do. It is the decay-only counterpart to
`HippocampusCapacityPressureHigh`, which cannot fire in this mode. Both ship in
[the alert rules](../deploy/observability/prometheus-alerts.yaml).

### `capacityMemories` scales pressure; it never evicts

Worth stating plainly, because a row capacity reads like a cap and is not one. Eviction is gated on
`consolidation.capacityBytes` alone — there is no row-count eviction anywhere. `capacityMemories`
contributes to the pressure calculation and nothing else, so a store configured with a row capacity
and no byte capacity has the feedback term but no hard bound.

That is still a real control loop rather than a decoration: pressure grows without limit, so at
`consolidation.capacityPressureExponent` 4.0 the threshold doubles at the configured row capacity and
is ten times higher at about 1.7 times it, which shortens lifetimes sharply past the target. But
nothing is ever deleted _because_ the row count is high, and the row count the store settles at is
wherever the arrival rate meets those shortened lifetimes — not the number configured. Set
`capacityBytes` if what you need is a bound.

## Capacity target

Value-threshold forgetting alone reaches an equilibrium but cannot be given a target, and it
cannot hold one at all when the arrival rate is not stationary: when everything remaining is
young, significant, or recently recalled, nothing falls below the deletion threshold no matter
how full the store is. This is the closed-loop half of [Forgetting modes](#forgetting-modes) —
reach for it when the store's size is a constraint rather than a consequence.
`consolidation.capacityBytes` (0 disables the mechanism) sets a hard target. After the normal
consolidation passes, each sleep cycle measures the store's used bytes (an estimate from the live
rows, the same definition on every driver; see
[What counts toward `capacityBytes`](#what-counts-toward-capacitybytes)) and, if the target is
exceeded, deletes memories in ascending order of their current decayed value until the excess is
reclaimed, then compacts the database.

`consolidation.capacityBytesFloor` adds hysteresis: once the target is crossed, eviction
reclaims down to the floor rather than the target itself, leaving headroom so the store does
not re-cross the target moments later and evict a sliver every cycle. A floor of 0 (or one
above the target) disables the hysteresis and eviction reclaims to the target.

Eviction uses the same value function as consolidation, so the least significant, least
connected, and least recently recalled memories are forgotten first, and an event stripped of
its last memory is deleted along with it. Unlike consolidation, eviction ignores
`consolidation.minimumAgeInDays` — the bound must be achievable even when everything in the
store is fresh. The one age-based protection eviction _does_ honour is the minimum retention
floor below.

### What counts toward `capacityBytes`

`used_bytes`, the figure `capacityBytes` and `capacityBytesFloor` are compared against, has one
definition on every driver:

> each memory's stored body and metadata, a fixed allowance per memory, event and link, and the
> content index's share.

It is an **estimate from the live rows**, not a measurement of the disk, and that is deliberate. No
server returns the space a `DELETE` frees to the filesystem, so a file-size reading would plateau at
its high-water mark and eviction would chase a figure that cannot drop. Because the estimate is
built from the same per-row figures eviction uses to predict what a deletion frees, the two are exact
complements: a pass estimated to free N bytes lowers the next reading by exactly N. The bodies count
**as stored**, so [body compression](performance.md#body-compression) shows up as headroom. The
allowances are measured per dialect and held to real storage by a test; they land within about 10%
of the disk the counted tables really occupy.

| Table                                       | Counted       | What it holds                                                                    |
| ------------------------------------------- | ------------- | -------------------------------------------------------------------------------- |
| `memories`                                  | counted       | each memory's stored body and metadata, plus a per-row allowance                 |
| `events`                                    | counted       | each event's name, description and metadata, plus a per-row allowance           |
| `memory_links`                              | counted       | a per-row allowance per link                                                     |
| `event_links`                               | counted       | a per-row allowance per link                                                     |
| `memories_fts`                              | counted       | the [content index](configuration.md#content-search)'s share, where the store keeps one |
| `memory_tombstones`                         | not counted   | the [forgotten log](operations.md#what-was-forgotten--the-forgotten-log)          |
| `search_outbox`                             | not counted   | the [delete outbox](configuration.md#the-delete-outbox)                          |
| `callback_queue`                            | not counted   | [deletion callbacks](operations.md#being-told-what-was-forgotten--outbound-callbacks) waiting to be sent |
| `change_log`                                | not counted   | the [change log](configuration.md#the-change-log)                                |
| `significance_levels`                       | not counted   | the [significance registry](api.md#the-registry-forgets-too)                     |
| `instances`                                 | not counted   | the [peer registry](operations.md#seeing-the-deployment) (server drivers)         |
| `schema_migrations`                         | not counted   | the schema ledger                                                                |
| `encryption_keys`                           | not counted   | the key ledger for [encryption at rest](configuration.md#encryption-at-rest)     |
| `memories.external_bytes`                   | separate axis | the payload a memory points at elsewhere: [`capacityExternalBytes`](#the-external-capacity-axis) |

Nothing that records what happened to the counted rows is counted. Each of those tables grows
precisely when something is going wrong (deletions backing up, a receiver down, every write being
logged), so counting it would let the record of what was evicted evict live memories to make room
for itself. The registries and ledgers are small and bounded by their own rules. None of them is
excluded from the **disk**: size it for `capacityBytes` plus the caps of whatever you have enabled
(see [the capacity target bounds the memories, not the
database](operations.md#the-capacity-target-bounds-the-memories-not-the-database)).

Two things are measured beside the estimate and never regulated on. `GetConsolidationStatus.ancillary`
reports the excluded tables, and `GetConsolidationStatus.footprint` (the `hippocampus.disk_bytes`
gauge) reports what the counted tables really occupy: per index on PostgreSQL, per table on MySQL
and MariaDB, and as the pages in use on SQLite. Read it against `used_bytes`. The gap is space the
engine has not handed back, which on the server drivers is mostly
[index bloat](operations.md#index-bloat-on-the-server-drivers).

Before 0.57.0 SQLite took `used_bytes` from its pages in use instead, less the excluded tables. That
counted the registry, the ledgers and the slack in partly filled pages, so the same data read larger
on SQLite than the estimate does, and a SQLite store's `used_bytes` drops once on upgrade.

## The external capacity axis

A memory does not have to hold its payload to govern it. `Memory.external_bytes` is the size of
something this store only **points at** — a trace in a column store, a blob in a bucket, a document
in another index — supplied by the client and never interpreted here: the service does not fetch it,
verify it, or know its address. `consolidation.capacityExternalBytes` (0, the default, disables the
axis) is the target that payload is held under, and `consolidation.capacityExternalBytesFloor` is its
hysteresis floor, read exactly as `capacityBytesFloor` is read against `capacityBytes`.

It exists because capacity pressure is the one control an age-based expiry cannot express, and
pressure measured on the wrong bytes is no control at all. A pointer-memory is a couple of hundred
bytes; the payload behind it might be forty kilobytes. Ten million of them is about 2 GB here against
about 400 GB there — off by more than two orders of magnitude, and _uncorrelated_, because the error
is a function of pointer overhead rather than of payload. A tiered TTL (`if(has_error, 30, 3) DAY`)
already covers per-record significance tiers and needs no daemon; what it cannot do is name a
**budget** and tighten when a traffic spike threatens it. That is what this axis restores when the
data being governed lives elsewhere.

Three properties are worth knowing before configuring it.

- **It is a third axis, never folded into `capacityBytes`.** That target bounds this store's own
  disk, and eviction's byte estimate is its exact complement, so counting external volume there would
  make eviction chase bytes that deleting a memory does not return to this disk — and would let a
  payload the store does not hold evict memories to reclaim space it is not using. `used_bytes` and
  `external_bytes` are reported separately everywhere, and neither is comparable with the other.
- **Eviction changes what it counts, not how it ranks.** One pass serves both axes: it deletes
  least-valuable-first until each target that is over has been brought back under its floor, so a
  store under its byte target and over its external one still evicts. Ordering by value _per byte_ is
  the tempting alternative and it is a different product — it changes forgetting from "the least
  valuable goes first" to "the worst value density goes first" — so the accumulator changed and the
  sort did not.
- **Nothing is deleted out there by this store.** It decides what should go and forgets its own
  record of it; telling the far system to delete the payload is the [`memory_forgotten`
  callback](operations.md#being-told-what-was-forgotten--outbound-callbacks). When the receiver is
  the system holding those payloads, that delivery is an _instruction_ rather than a notification,
  and [`callbacks.backlogPolicy`](configuration.md#when-a-forget-callback-is-an-instruction-not-a-notification)
  is how a deployment says so — `retain` or `stall` rather than the default `abandon`, which
  discards deletions at the queue's caps and orphans the payloads behind them. Leave the far end's
  own expiry configured as the outer bound regardless: a controller that has stopped running
  publishes no instructions at all.

The axis costs nothing when it is off: `external_bytes` defaults to 0 on every memory, and the sum
behind the utilisation is only measured when a target is configured. It is reported by
`PreviewConsolidation`, `ExplainConsolidation` and the `hippocampus.external_bytes` /
`hippocampus.capacity_external_bytes` / `hippocampus.retained_external_bytes` /
`hippocampus.external_bytes.evicted` instruments.

## Minimum retention

`consolidation.minimumRetentionInDays` (0, the default, disables it) is a hard floor that
protects recent items from being reaped at all — by value-based consolidation _and_ by capacity
eviction. Any memory or event whose age is less than this many days is never deleted by a sleep
cycle's decay passes, whatever its decayed value and however full the store is: **retention
overrides the capacity target**. The one rule it does not override is the
[maximum retention](#maximum-retention) below, which is measured differently and is a ceiling. It is the guarantee to reach for when data must be kept for a fixed window
regardless of significance (a compliance or audit requirement, say).

This is a stronger, separate guarantee from `consolidation.minimumAgeInDays`. `minimumAgeInDays`
only defers _value-based_ consolidation and is deliberately ignored by capacity eviction, so an
item younger than it can still be evicted when the store is over its byte target.
`minimumRetentionInDays` closes that gap: a retained memory is excluded from the eviction
candidate pool entirely rather than merely ranked last, so eviction cannot touch it even if that
leaves the store above `capacityBytes`. Setting `minimumRetentionInDays` at or above
`minimumAgeInDays` makes the latter redundant.

Age for retention is measured from the same decay timestamp everything else uses — a memory's
creation time or its most recent recall, an event's start or end — so recalling a memory renews
its retention window along with its decay clock. Because that timestamp is never earlier than
creation, a retained item is always kept for at least `minimumRetentionInDays` after it was
created. An event holding even one retained memory is itself kept alive: eviction still counts
the retained memory toward the event's total, so the event is never seen as fully evicted and
deleted out from under it.

Retention is a floor, not a cap: it can hold the store above `capacityBytes` — or above
`capacityExternalBytes` — if enough recent, protected data accumulates. Size it against your write
rate so the retained working set fits the capacity you have provisioned. `hippocampus.retained_bytes`
and `hippocampus.retained_external_bytes` are what make that visible: each approaching its own target
means eviction can no longer bring that axis back under it, and the service logs a warning saying so.

## Maximum retention

`consolidation.maximumRetentionInDays` (0, the default, disables it) is a **ceiling**: a memory
stored longer ago than this many days is deleted by the next sleep cycle, whatever its value and
however recently it was recalled. Every other rule in the store is a judgement about value; this
one is not, and it exists for the requirements that are not about value either — a
storage-limitation policy, a log-retention rule, a contractual deletion deadline.

The decay rules cannot express one on their own. Recall resets the decay clock, so a memory read
often enough is never forgotten, which is the design; but it also means "never keep anything longer
than 90 days" had no setting. So the ceiling is measured from **when the memory was stored** — not
from its last recall, which would make it the decay clock again with a harder edge.

Three things follow from it being a ceiling:

- **It runs first in the cycle**, before consolidation and eviction, so a memory past it is reported
  as expired (`memories_expired` in `GetConsolidationStatus` and the `sleep_completed` callback,
  `hippocampus.memories.expired`, rule `expiry` in the forgotten log, cause `expiry` in callbacks)
  rather than as whatever decay pass happened to reach it.
- **It overrides `minimumRetentionInDays`.** A ceiling a floor can lift is not a ceiling. Startup
  refuses a maximum at or below the minimum, so the two only meet for a memory recalled recently
  after a long life — retention is measured from the last recall, the ceiling from creation — and
  there the ceiling wins.
- **It applies to memories.** An event left empty by expiry is deleted with its last memory, as
  eviction does; an event's own age is not subject to it.

`PreviewConsolidation` counts what it would take, and `ExplainConsolidation` reports
`days_until_expiry` per memory — exact rather than projected, since it depends only on the date —
and pulls `days_until_forgotten` forward when the ceiling comes first. Like a stall on the decay
passes, a [stalled cycle](configuration.md#outbound-callbacks) holds expiry back too: its deletions
are the same instruction to whatever holds what a memory pointed at.

## Checkpoint-triggered eviction

This mechanism is SQLite-only (it measures SQLite's on-disk WAL file; the Postgres driver
rejects the setting at startup). WAL mode makes every acknowledged write durable immediately,
but the WAL file itself only shrinks back down when a sleep cycle's `Preserve` step checkpoints
it — so under a sustained high write
rate, the on-disk WAL can grow well past the logical `capacityBytes` target in the gap between
timed sleep cycles. `consolidation.walTriggerBytes` (0 disables the mechanism) sets a size for
the WAL file itself: whenever it's exceeded, an out-of-cycle sleep runs immediately rather than
waiting for the next `sleep.periodSeconds` tick, so the checkpoint (and any consolidation or
eviction it finds due) happens sooner. The check runs every few seconds against the WAL file's
size on disk, independent of `sleep.periodSeconds`, and — like the manual `Sleep` RPC — shares a
single in-flight sleep cycle with the timer rather than running a second, overlapping one.

## Summarisation

Consolidation and eviction can only delete memories outright. Summarisation offers a third
option — for an event whose memories have accumulated enough to be worth condensing, and gone
quiet for long enough that they are unlikely to be added to again, replace them with a single
memory that carries the gist instead of losing the detail entirely. The service has no
visibility into memory content (bodies are opaque), so it cannot write that gist itself; a
client must supply it, typically after inspecting the event's memories via `GetEventById`.

Two RPCs support this:

- `GetSummarisationCandidates` returns the events identified by the most recent sleep cycle as
  candidates: at least `consolidation.summarisationMinMemories` unsummarised memories (0
  disables the scan), all of them last touched — created or recalled — more than
  `consolidation.summarisationMinAgeInDays` ago. Requiring every memory in the group to have
  gone quiet avoids flagging an event that is still being actively written to. The list is
  capped at `consolidation.summarisationMaxCandidates` events (0 leaves it unbounded) and is a
  point-in-time snapshot, refreshed each sleep cycle and not updated in between — with one
  exception: an event this service summarises is dropped from the list immediately, by either RPC or
  by auto-summarisation, so it is never re-offered as a candidate it has already condensed. The
  response also carries `scan_enabled`, because an empty list means one of two opposite things —
  nothing is due yet, or this instance does not scan at all (the threshold is 0, or it is a replica
  and runs no sleep cycle). A client presenting an empty list should branch on that flag, not on the
  list.
- `ReplaceMemoriesWithSummary` deletes every memory associated with the given event and inserts
  the caller-supplied summary memory in their place, in a single transaction. The summary is
  validated (and checked against `memory.minimumSignificance`) before anything is deleted, so a
  rejected summary leaves the original memories untouched. The new memory is flagged
  `is_summary`; it decays and can be recalled like any other memory, and — since it no longer
  meets the memory-count threshold on its own — will not be re-offered as a candidate until
  enough fresh, unsummarised memories accumulate against the same event again.

Both are reachable from the embedded console. The Events tab has two modes, **List** and
**Summarise**; the second loads the scan's list on demand. Opening an event from it (or by clicking
its name in the events list, or an event id in any results table) shows its memories at the top of
the Events tab with a **Summarise…**
button beneath them, which takes the summary text and calls `ReplaceMemoriesWithSummary`. A second
**Summarise with the LLM** button appears beside it where the deployment has one configured — see
below. Both confirm first, naming how many memories go, because neither can be undone.

Summarisation runs between consolidation and eviction each sleep cycle: it surfaces candidates
after decay-based consolidation has already cleared out the truly worthless memories, and before
capacity pressure would otherwise force eviction to delete valuable-but-numerous memories from
those events outright.

### Embedded LLM (Ollama)

By default the service cannot write a summary itself — a client supplies it. Enabling the optional
embedded LLM (an [Ollama](https://github.com/ollama/ollama) server) lets the service author the
summary instead, using the one component that is allowed to read memory content. It is off by
default; when disabled the service behaves exactly as above.

- `SummariseMemories` (`POST /v1/events/{event_id}/summarise`) reads the event's memories, sends
  their text bodies to the LLM to generate a summary, then replaces the memories with it in one
  transaction — the same delete-and-insert `ReplaceMemoriesWithSummary` performs, but with the
  service authoring the summary. Binary memories are excluded from the prompt (their bodies are
  opaque, not text) but are still replaced. The summary's significance defaults to the highest
  significance among the replaced memories unless the request sets `significance`/`placement`. It
  fails with `FAILED_PRECONDITION` when no summariser is configured or the event has no text
  memories, `NOT_FOUND` for an unknown event, and `UNAVAILABLE` when the LLM call fails. Like
  `ReplaceMemoriesWithSummary`, it is a writer-tier RPC. `WhoAmI` reports `summariser_enabled` so a
  client can offer it only where it will serve rather than discovering its absence through a
  `FAILED_PRECONDITION` — which is how the console decides whether to show its **Summarise with the
  LLM** button.
- **Automatic summarisation during sleep** (`llm.autoSummarise`, off by default) makes the sleep
  cycle summarise the candidates the scan just identified, instead of only surfacing them for a
  client. It is best-effort: a per-event failure (unreachable model, an event that changed since
  the scan) is logged and skipped without failing the cycle, and a summarised event is dropped from
  the candidate list. It has effect only when both a summariser is configured (`llm.enabled`)
  and the candidate scan is enabled (`consolidation.summarisationMinMemories > 0`). It is off by
  default so enabling the LLM does not silently start rewriting stored memories — turn it on
  deliberately.

Configuration (`llm.*` — renamed from `ollama.*` in v0.42.0, which is still read; see
[Model providers](configuration.md#model-providers)):

| Key                   | Default                  | Meaning                                                                                                                          |
| --------------------- | ------------------------ | -------------------------------------------------------------------------------------------------------------------------------- |
| `llm.enabled`         | `false`                  | Enable the embedded summariser. When false, `SummariseMemories` returns `FAILED_PRECONDITION` and auto-summarisation is a no-op. |
| `llm.provider`        | `ollama`                 | `ollama` (native `/api/generate`) or `openai` (any OpenAI chat-completions endpoint).                                            |
| `llm.address`         | `http://localhost:11434` | Base URL of the model server. Under `openai` it normally ends in `/v1` and is taken exactly as given.                            |
| `llm.apiKey`          | none                     | Bearer token, sent by both providers when set. Injectable as `HIPPOCAMPUS_LLM_APIKEY`.                                           |
| `llm.model`           | `llama3.2`               | Model tag or id used for generation.                                                                                             |
| `llm.autoSummarise`   | `false`                  | Summarise scan candidates automatically during the sleep cycle.                                                                  |
| `llm.timeoutSeconds`  | `120`                    | Per-call timeout for one summarisation request.                                                                                  |
| `llm.maxMemories`     | `200`                    | Cap on how many memory bodies go into one prompt.                                                                                |
| `llm.promptCharLimit` | `32000`                  | Cap on the total characters of memory bodies in one prompt.                                                                      |
| `llm.systemPrompt`    | built-in                 | Override the instruction sent to the model.                                                                                      |
| `llm.temperature`     | model default            | Sampling temperature; a low value keeps summaries faithful. Zero omits the parameter entirely.                                   |

The last four bound and shape the prompt, and they apply to **both** providers: how much of the
store leaves the process is a property of the service rather than of whichever client is configured.

Deploy Ollama alongside the service with the optional `ollama` compose profile (see the comments
in `docker-compose.yaml`); it must have the configured model pulled
(`docker compose exec ollama ollama pull <model>`). To use a model endpoint you already have
instead, set `llm.provider` to `openai` — see
[Model providers](configuration.md#model-providers).
