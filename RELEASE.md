# Releasing Hippocampus

Releases are driven entirely by **semver git tags**. A tag such as `v1.2.3` is simultaneously the
release label, the Go module version, and — stamped into the binary at build time — the version the
running service reports through `--version`, the `/healthz` body, and the OTEL `service.version`
attribute. Because all of these derive from the one tag, they can never drift out of lockstep.

Pushing the tag triggers `.github/workflows/release.yaml`, which runs the test suite as a gate,
creates the GitHub release, and publishes the container image to GHCR. Coverage is reported to
Coveralls separately by the CI workflow on push to `main` (see below). The steps below are the local
pre-flight plus the one command that starts all of that.

## One-time setup

- **`COVERALLS_TOKEN` repository secret** — the CI workflow reports coverage to Coveralls with it on
  every push to `main`. Set it under **Settings → Secrets and variables → Actions** (or
  `gh secret set COVERALLS_TOKEN --repo fastbean-au/hippocampus`). No token is ever committed.
- **`HOMEBREW_TAP_TOKEN` repository secret** — a cross-repo credential with write access to
  [`fastbean-au/homebrew-tap`](https://github.com/fastbean-au/homebrew-tap), used by the
  `bump-homebrew` job to push the updated formulae. The built-in `GITHUB_TOKEN` cannot push to
  another repository, so this is required for the tap to auto-update. Its only actions are cloning
  the tap and pushing a commit, so it needs exactly one permission — **repository contents,
  read/write** — and nothing more:
  - **Fine-grained PAT (recommended):** resource owner `fastbean-au`, _Only select repositories_ →
    `homebrew-tap`, permissions **Contents: Read and write** (Metadata: Read-only is mandatory and
    auto-added). Grant nothing else — in particular **not** _Workflows_: the bump only edits
    `Formula/*.rb`, never `.github/workflows/`, and a fine-grained token is rejected on a push that
    touches workflow files, so omitting it is both sufficient and a guard. Set an expiry and rotate
    it. (If `fastbean-au` is an org, fine-grained PATs may need org approval.)
  - **Classic PAT:** `public_repo` scope suffices for the public tap (`repo` if it is ever private) —
    broader, since classic tokens cannot be scoped to a single repository.
  - **Deploy key alternative:** a per-repo SSH key with write access added to the tap's _Settings →
    Deploy keys_ is the tightest scope, but the `bump-homebrew` checkout step must then use
    `ssh-key:` instead of `token:`.

  **Optional** — when the secret is absent the job self-skips (it does not fail the release), so a
  fork or a repo without the tap configured is unaffected. If the tap's `main` is branch-protected to
  require PRs, exempt this credential or the direct push will fail.

- **`SATELLITE_DISPATCH_TOKEN` repository secret** — a cross-repo credential used by the
  `notify-satellites` job to `POST /repos/fastbean-au/<repo>/dispatches` at each repository that
  tracks this one, so each re-pins and opens its own bump pull request. The built-in `GITHUB_TOKEN`
  is scoped to this repository and cannot dispatch to another, which is the whole reason this
  exists. **The secret carries no scope of its own** — it is an encrypted value, and GitHub will
  never show it to you again — so everything below is about the credential stored _in_ it, which is
  what the dispatch is actually authorised by. It lives in your account
  (**github.com/settings/personal-access-tokens** for fine-grained, **/settings/tokens** for
  classic), not in the repository, and that page is where its repository list and its expiry are.
  - **The targets it must reach** are every repository in the job's dispatch loop:
    `hippocampus-obsidian`, `hippocampus-otel-collector`, `hippocampus-llamaindex`,
    `hippocampus-langgraph` and `hippocampus-gen`. **Adding a dispatch target is therefore three edits, not one**: the loop in
    `release.yaml`, the table in [`scripts/family-status.py`](scripts/family-status.py) — which
    [`family_test.go`](cmd/hippocampus/family_test.go) will fail the build over if you forget — and
    this token's repository list, which nothing can check for you. `hippocampus-gen` was added in
    0.50.0 and is exactly that case.
  - **Fine-grained PAT:** resource owner `fastbean-au`, _Only select repositories_ → the four above,
    permission **Contents: Read and write** (what the dispatch endpoint requires; Metadata:
    Read-only is mandatory and auto-added). Grant nothing else. A target missing from the
    repository list fails as a **403** (`Resource not accessible by personal access token`), which
    is what `hippocampus-gen` returned on 0.50.0, 0.51.0 and 0.51.1.
  - **Classic PAT:** `public_repo` covers every public repository in the family, so a new target
    needs no token change at all — broader than the fine-grained option, and that breadth is the
    trade.

  **Optional, and silent when absent**, which is the part worth knowing: with no secret the job
  logs a notice and skips, and a single unreachable target logs a warning — neither fails a release
  that has already published everything else. So the symptom of a lapsed or under-scoped token is
  not a red release, it is pins that quietly stop moving. That is what `scripts/family-status.py`
  and the weekly `family-status` workflow are there to catch, but they catch it up to a week later,
  so set an expiry you will notice and rotate it deliberately.

- **`PUBLISH_PYPI` repository variable** — set it to `true` to have the `publish-python` job upload
  the `hippocampus-client` package to PyPI. Authentication is **trusted publishing** (OIDC), so
  there is no API token to store: configure the publisher on PyPI first (project
  `hippocampus-client`, owner `fastbean-au`, repository `hippocampus`, workflow `release.yaml`, **no
  environment** — the workflow declares none, and PyPI requires the two to agree), then set the
  variable under **Settings → Secrets and variables → Actions → Variables**.

  **Optional**, and the gate is a variable rather than something self-detecting because nothing in
  the runner can tell whether PyPI has been configured — with `id-token` permission the OIDC
  variables are always present, so the job would simply fail at the upload. With it unset the job
  still stamps the version, builds both distributions, verifies the wheel imports, and attaches them
  to the GitHub release; only the upload is skipped.
- **`PUBLISH_NPM` repository variable** — the same gate for the `publish-typescript` job and the
  `hippocampus-client` npm package, also trusted publishing (npm 11.5+), so again no token to store.
  One difference: npm attaches a trusted publisher to a package that already exists, so the **first**
  publish is by hand, from the tarball that release attached (`npm publish
  hippocampus-client-X.Y.Z.tgz --access public`). Then add the publisher on npmjs.com (repository
  `fastbean-au/hippocampus`, workflow `release.yaml`, no environment) and set the variable. Unset,
  the job still stamps, builds, tests, packs, installs the tarball into a clean project and attaches
  it to the GitHub release.
- **Git hooks** — point git at the tracked hooks once per clone: `git config core.hooksPath hooks`.
- GHCR publishing needs no secret: the workflow authenticates with the built-in `GITHUB_TOKEN`.

## Local pre-flight

**[`scripts/release.sh`](scripts/release.sh) runs steps 1–3 and 8–9 for you** — the mechanical ones.
What is left below is the four judgement calls it cannot make (the benchmarks, the coverage review,
the compatibility question and the site question) and the writing of the changelog entries
themselves, which must be done _before_ the script is run: it rolls what is in `[Unreleased]` and
refuses when that section is empty.

Most of the mechanical checks are also enforced by `hooks/pre-commit`.

The script also moves the Kubernetes overlays' image pin to the version it cuts
(`scripts/pin-k8s-image.sh`) and commits it with the changelog, so `kubectl apply -k` from the tag
runs the image that tag publishes.

1. `go mod tidy` — no unexpected `go.mod`/`go.sum` churn.
2. `go vet ./...`
3. `golangci-lint run`
4. Benchmarks (on demand — not CI-gated):
   `go test -bench=. -timeout 300s ./db -run XXX > bench.out`, then update any tables/graphs and
   compare with `benchstat` when `hippocampus/sleep.go`, the db scans, or the schema changed.
5. Coverage review:

   ```sh
   go test -coverprofile=coverage.out $(go list ./... | grep -v '/cmd/')
   go tool cover -html=coverage.out -o coverage.html
   ```

   Open `coverage.html` and confirm nothing important regressed. (`cmd/` is excluded here and in the
   release workflow — the main-package wiring is covered by the docker smoke tests in CI, not unit
   coverage.)

6. **Compatibility question: does this release reject any input the last one accepted?** Ask it of
   every validation rule that changed — a narrowed range on an existing key, a new rule about how
   two keys combine, a default that moved — and ask it about the values a deployment in the field
   plausibly holds, not the ones in this repository. `TestShippedConfigsAreValid` covers what is in
   the tree and covers only that; the configurations a tightened check actually breaks are by
   definition the ones whose author could not see them, which is how 0.41.0 stopped two instances on
   the public demo from starting. `hippocampus --check-config -c <file>` answers it for a single
   configuration, so an unfamiliar one — an operator's, a deployment's — can be tried against the
   new binary before the release rather than after it.

   Refusing configuration a previous version accepted is a **breaking change** even though no key
   was removed or renamed, and it presents as a service that no longer starts. Anything this turns
   up is a **Breaking** entry in step 8, naming the values that are no longer accepted and what to
   set instead — not merely the rule that changed — plus the version increment
   [Compatibility](#compatibility) requires. The contract has `proto-breaking` to compare it against
   the previous tag and the stored schema has the version ledger and the upgrade fixtures;
   configuration has this question, and nothing else.

7. **Site question: does anything in this release need a paragraph on the public site?** Read the
   `[Unreleased]` entries you are about to roll and ask it of each one — a capability that is now
   there, a package that now exists, an instruction the release has just invalidated. The site is
   its own repository ([`hippocampus-demo-site`](https://github.com/fastbean-au/hippocampus-demo-site)),
   on its own release train, and nothing relates its copy to a tag, so this question is the whole
   mechanism.

   It is asked here, next to the changelog, because this is the one moment the missing paragraphs
   are already being written. And it is asked at all because the two failures differ in cost: an
   unlisted feature is a missed opportunity, while an instruction the release has **invalidated** is
   a reader sent down a road that no longer works. 0.43.0 shipped exactly that — the landing page
   told a Python reader to generate a client from the proto on the day `hippocampus-client` was
   published *because* that path yields a module which installs cleanly and raises on first import.
   Silent about the new thing and wrong about the old one, for a month.

   A "yes" is a commit in that repository and a deploy, which belongs with the rest of
   [After the release](#after-the-release) rather than here. Note that the guard in that repo
   (`showcase/check-consistency.sh`) holds its own copies of the stack to each other and says
   nothing about this one; there is no mechanical check in this direction, which is why there is a
   question.
8. Update [`CHANGELOG.md`](CHANGELOG.md): rename the `[Unreleased]` heading to the version and its
   date, open a fresh empty `[Unreleased]` (bare, with no version marker), and add the two link
   references at the foot of the file. Anything under **Breaking** must also be reflected in the
   release notes people actually read — see [Compatibility](#compatibility) below. If the release
   you are heading towards is a **major** increment, say so in the heading while the work is in
   flight — `## [Unreleased] (v2.0.0)` — which is what stands the contract gate down; renaming the
   heading here is what clears it again.
9. Land all changes on `main` (PR merged, or pushed) — the tag should point at the commit you intend
   to release.
10. **If this release changed the stored schema**, add its tag to `DEFAULT_TAGS` in
    [`scripts/schema-fixtures.sh`](scripts/schema-fixtures.sh) and regenerate — after the tag exists,
    so it is the last step rather than part of the pre-flight:

    ```sh
    scripts/schema-fixtures.sh --driver all vX.Y.Z
    ```

    The fixtures are what `db/schema_upgrade_test.go` replays, and they are the only test of
    upgrading a store that a previous release actually wrote. The guard already refuses a migration
    with no fixture predating it, so this cannot be forgotten for an _old_ band; what it cannot catch
    is the **newest** band having none — and that is the band a real upgrade comes from. Commit the
    generated files.

The script goes further than steps 1–3 on one point: it also builds, vets and tests each integration
module (`integrations/mcp`, `cli`, `eventsource`, `ingestor`, `objectstore`,
`otel/hippocampusexporter`) and runs
the embedded console's JavaScript tests, because all of them are released from this same tag and a
broken one must not ship. Pass `--skip-checks` to re-run after a failure you have already
investigated.

## Compatibility

What a version number promises, and what is exempt, is stated once in
[`CHANGELOG.md`](CHANGELOG.md#compatibility) rather than repeated here. Three parts of it are the
release process's business:

- **The contract is gated, not merely documented.** The `proto-breaking` CI job runs `buf breaking`
  on `contract/hippocampus.proto` against the most recent release tag reachable from the commit, so
  an accidental field renumbering or a removed RPC fails the build before it can ship. Configuration
  and rationale live in [`contract/buf.yaml`](contract/buf.yaml).
- **The gate reports always, but only binds where semver says a break is not permitted.** It stands
  down — running, printing its findings, and leaving the job green — in the two cases where the
  version number already licences the break: when the baseline tag is **pre-1.0** (semver allows a
  break in any 0.x release, and this project has taken several), and when the next release is a
  **major increment**. Everywhere else a finding fails the build. The point is that a gate which
  goes red on a permitted, documented break is a gate people stop reading; a stood-down report is
  still worth reading, and reviewing it is part of the pre-flight below.
- **A major increment must be declared in the changelog to stand the gate down.** CI runs on `main`
  before the tag exists, so it takes the intended version from the `[Unreleased]` heading:

  ```markdown
  ## [Unreleased] (v2.0.0)
  ```

  Only a **major** increment over the baseline stands the gate down; declaring a minor or patch
  leaves it binding, which is most of the reason to declare one. Anything the parser does not
  recognise — no marker, a typo, a version below the baseline — leaves the gate binding too, so a
  mistake shows up as a red build rather than as a silently disabled check. Step 7 of the pre-flight
  clears the marker along with the heading, so it never outlives its release.

- **Configuration has no gate, only the question in step 6.** A break there is not a key that
  disappeared — that one is obvious, and shows up in a diff of the documentation. It is a key that
  stayed exactly where it was and stopped accepting a value it used to take: a narrowed range, a
  tightened pairing rule, a bound that moved. `buf breaking` has nothing to compare, the tests in
  this repository only ever see the configurations in this repository, and the deployments the rule
  breaks are by construction the ones its author could not see — so the only thing standing between
  a tightened check and a service that will not restart is somebody asking. It is worth asking of
  every startup validation that changed in the release, and worth answering with
  `--check-config` against a configuration that did not come from this tree.

- **A deliberate break needs three things**, in this order: agreement that it is worth doing _now_
  (pre-1.0 is far cheaper than after — every generated client is a copy of the contract, and there
  are more of them each release); a **Breaking** entry in the changelog saying what a caller must
  change, not merely what changed; and a major version bump, or — while the leading version
  component is 0 — a minor one, which semver permits and this project has used. The gate does not
  stand in the way: it compares against the previous release, so the first tag carrying the new
  contract becomes the new baseline automatically.

## Cut the release

```sh
scripts/release.sh --minor          # or --patch, --major, or --version 1.2.3
```

That runs the pre-flight above, rolls the changelog (step 8), commits it, and creates the tag.
Choose the increment with normal semver rules: patch for fixes, minor for backward-compatible
features, major for breaking changes — remembering that pre-1.0, a breaking change goes in a minor.

**It does not push.** Pushing is what starts the release workflow, so it stays a separate,
deliberate action; the script prints the two commands:

```sh
git push origin main
git push origin v1.2.3
```

### What the script refuses, and why

The manual process drifted badly once: seventeen releases (v0.24.0 through v0.32.2) shipped without
the changelog step ever being done, so every entry since v0.23.0 accumulated under one `[Unreleased]`
heading. Nothing
caught it, because the tag is what triggers a release and the changelog was not on that path. The
script puts it on that path and stops on each way that goes wrong:

- **The `[Unreleased]` section is empty.** There is nothing to release, and cutting anyway would
  publish a version whose changelog entry is a blank heading.
- **The changelog's newest version heading is not the current tag.** Releases shipped without being
  rolled, so cutting now would file all of them under one version. `--allow-drift` accepts it
  deliberately.
- **The `[Unreleased]` heading declares a different version** than the one being cut — the
  `## [Unreleased] (v2.0.0)` marker that stands the contract gate down must name the release it is
  standing down for, and rolling the heading is what clears it.
- **The tree is dirty, the branch is not `main`, or `HEAD` is not `origin/main`** — a tag must point
  at a commit others have, or the workflow builds a revision nobody else can reproduce.
- **The version is not ahead of the current tag**, or already exists.

Everything the changelog needs is derived: the date, the `[Unreleased]` → version roll, the fresh
bare `[Unreleased]`, and both link references at the foot.

A **major** increment still needs its `## [Unreleased] (v2.0.0)` marker declared in the changelog
while the work is in flight — that is what stands the contract gate down (see
[Compatibility](#compatibility)); the script clears it when it rolls the heading.

## What the workflow does

`.github/workflows/release.yaml`, on any `v*` tag:

1. **`release` job** — runs `go test` against real Postgres, MySQL, and OpenSearch service
   containers (so the gate reflects the integration tests, not just the SQLite paths) as a gate,
   then `gh release create` builds the GitHub release with auto-generated notes from the tag.
   Coverage is not reported here — a tag-triggered run would file it under the tag ref, leaving the
   `?branch=main` badge stale; the CI workflow reports coverage to Coveralls on push to `main`. The
   generated notes are a commit list, not the compatibility record; that is `CHANGELOG.md`, written
   in the pre-flight above and already on the tagged commit.
2. **`binaries` job** (gated on `release`) — cross-compiles `hippocampus`, the `hippo` command-line
   client, and `hippocampus-mcp` (plus the four event-sourcing bridges) for `linux`, `darwin`, and
   `windows` on `amd64` and `arm64` (pure Go, CGO disabled, so the whole matrix builds on one
   runner), archives each with `LICENSE` (`.tar.gz`, or `.zip` for Windows), then repackages the
   Linux `hippocampus` binary into `.deb`/`.rpm` packages (via nfpm, `amd64`/`arm64` — carrying the
   systemd unit and a default config, see [`deploy/nfpm/`](deploy/nfpm/)), and attaches every archive
   and package plus a `checksums.txt` (generated last, so it covers the packages too) to the release.
   This is what lets someone run the CLI or the MCP bridge — which an MCP host spawns locally over
   stdio — without a Go toolchain, and install the service natively without a container.
3. **`publish` job** (gated on `release` succeeding, so a red build publishes nothing) — builds two
   images and pushes them to GHCR, each tagged with the full version (`1.2.3`), the rolling
   `major.minor` (`1.2`), and `latest` for non-prerelease tags: the service image at
   **`ghcr.io/fastbean-au/hippocampus`** and the MCP-bridge image (Dockerfile `target: mcp`) at
   **`ghcr.io/fastbean-au/hippocampus-mcp`**. The tag is passed as `--build-arg VERSION=v1.2.3`, so
   each published binary reports the release version.
4. **`bump-homebrew` job** (gated on `binaries`, so the assets and `checksums.txt` exist first) —
   updates the [`fastbean-au/homebrew-tap`](https://github.com/fastbean-au/homebrew-tap) formulae to
   the new release: it downloads the release's `checksums.txt`, runs
   [`deploy/homebrew/bump-formulae.py`](deploy/homebrew/bump-formulae.py) to rewrite the version and
   per-arch `sha256`s in `hippocampus`, `hippocampus-cli`, and `hippocampus-mcp`, then commits and
   pushes to the tap. Requires the `HOMEBREW_TAP_TOKEN` secret above; **self-skips** when it is
   absent (so the release still succeeds).

5. **`publish-python` job** (gated on `release`) — publishes the `hippocampus-client` Python
   package. The tag is stamped into `integrations/python/src/hippocampus/_version.py` (PEP 440 has
   no leading `v`, so it is stripped, and a tag that is not a valid version stops the job), both
   distributions are built, and **the wheel is installed into a clean environment and imported
   before anything is uploaded**. That last step is not ceremony: the gRPC stubs are generated from
   the contract at build time rather than committed, so the one failure this package can ship is a
   wheel with no stubs in it — which installs cleanly, raises `ModuleNotFoundError` on first import,
   and passes every test in the suite, because the tests run against the source tree. The upload is
   gated on the `PUBLISH_PYPI` variable above; the distributions are attached to the GitHub release
   either way.

   The **`publish-typescript` job** (also gated on `release`) does the same for the npm package: the
   tag is stamped into `integrations/typescript/package.json` and `src/version.ts` and both are read
   back, the client is generated, built and tested, and **the packed tarball is installed into an
   empty project and both entry points imported** before anything is uploaded — its generated code
   is gitignored, so a tarball packed from an unbuilt tree is the one failure it can ship. Gated on
   `PUBLISH_NPM`; the tarball is attached to the GitHub release either way.
6. **The remaining image jobs**, each gated on `release` and each publishing to GHCR with the same
   three tags as job 3:

   - the **`publish-eventsource-bridges` job** — a matrix over the brokers (`nats`, `mqtt`,
     `rabbitmq`, `kafka`, `bluesky`) through the one `BROKER`-parameterised Dockerfile;
   - the **`publish-ingestor` job**;
   - the **`publish-objectstore-agents` job** — a matrix over `object-gateway` and `object-reaper`,
     through the one `COMMAND`-parameterised Dockerfile.

7. **`notify-satellites` job** (gated on `release`, `publish-python`, `publish-typescript` and
   `publish`) — fires a `repository_dispatch` carrying the tag
   at each of the five repositories that track this one, so each can re-pin what it tracks and open
   a pull request carrying the result of building against it. What each re-pins differs, so the
   payload is only the tag: `hippocampus-obsidian` raises its `hippocampus-client` dependency to the
   tarball `publish-typescript` attaches and builds against it, `hippocampus-otel-collector` raises its `require` and tidies,
   `hippocampus-llamaindex` and `hippocampus-langgraph` raise the client wheel their tests install
   (the store also running its live suite against this release's image, which is why the job waits
   for `publish` too), and `hippocampus-gen` raises the same `require` the collector does. Authentication is the `SATELLITE_DISPATCH_TOKEN` PAT,
   because the built-in `GITHUB_TOKEN` is scoped to this repository and cannot dispatch to another;
   without the secret the job logs a notice and skips. A dispatch that fails turns the job **red**
   once every satellite has been tried, naming each one that was not told. That does not undo the
   release, because nothing depends on this job and everything has already published. It is how
   you find out to bump that satellite by hand from its own Actions tab. It used to be a warning
   on a green run, which is how `hippocampus-gen` missed three releases in a row (0.50.0 to 0.51.1)
   on a token whose repository list did not include it.

   **Only a satellite whose consumed surface moved is told.** Each satellite's entry in
   `scripts/family-status.py`'s `SURFACE` table names the paths it builds against (the OpenAPI
   document for the plugin, `contract/` and `types/` for the collector, `contract/` for the
   generators, the proto plus `integrations/python/` for the LlamaIndex and LangGraph adapters), and
   the job asks
   `--dispatch-targets` which of them changed between the pin on each satellite's `main` and this
   tag. So a release changing none of them — most patches — re-pins nothing, and in particular does
   not raise the plugin's declared minimum service version for no reason; a patch that _does_ touch
   one (a `types` bound the collector compiles in) is dispatched like any other release. The same
   table decides whether the weekly status report calls a pin stale, so the two cannot disagree. Any
   uncertainty — the filter failing, a comparison at GitHub's 300-file cap — tells the satellite.

   `hippocampus-gen` is the one receiver with **no release to cut**: its five generator images
   publish from `main` on push, so merging its bump pull request is the whole release. That also
   makes its bump the only build the new pin gets — there is no CI workflow in that repository — so
   a red one there matters more than elsewhere, not less.

   **What happens after that dispatch is the satellite's own business, and for three of them it is
   now automatic.** `hippocampus-llamaindex`, `hippocampus-langgraph` and
   `hippocampus-otel-collector` each carry a
   `release-on-bump` workflow: when a raised pin lands on `main` it re-runs that repository's tests,
   derives the tag **from the pin**, tags it, and dispatches its own `Release`. That derivation is
   the point rather than the convenience — both declare that their version line continues this
   one's, and cut by hand it did not: `hippocampus-llamaindex v0.48.0` pins service `v0.47.0` and
   `hippocampus-otel-collector v0.48.0` requires `v0.47.0`, both having been tagged before their
   v0.48.0 bump merged. A number claiming a correspondence it does not have is worse than no number,
   because nothing about it looks wrong. `hippocampus-obsidian` is deliberately **not** automated:
   its tag is a user-facing plugin version on Obsidian's community registry, and its bump also
   raises the minimum service version the plugin declares, so releasing it is a judgement call.
   (A tag created with the built-in `GITHUB_TOKEN` does not trigger `on: push: tags:`, which is why
   those workflows dispatch `Release` explicitly rather than relying on the tag push.)

The release therefore runs **ten** jobs, and this section described five of them until 2026-09-12 —
`publish-llamaindex`, `publish-ingestor` and `publish-objectstore-agents` were absent outright, and
two others were named in a trailing clause that also called five brokers four. That is the drift
step 7 of the pre-flight exists to ask about, pointed at this file rather than at the site: a module
can be added, wired into the release, and never reach the document describing what a release does.
(`publish-llamaindex` and `publish-otel-collector` have since gone the other way, to the satellite
repositories — which is the drift's mirror image, and caught by the same guard.)
[`TestReleaseDocumentsEveryWorkflowJob`](cmd/hippocampus/release_test.go) now holds the two together
in both directions, on the same reasoning as the alert-rule guards — a list copied into prose that
nothing executes is exactly what drifts.

## After the release

- Verify the GitHub release page, its generated notes, and the attached binary archives, `.deb`/
  `.rpm` packages, and `checksums.txt`.
- Verify the service image: `docker pull ghcr.io/fastbean-au/hippocampus:1.2.3` and
  `docker run --rm ghcr.io/fastbean-au/hippocampus:1.2.3 --version` should print `v1.2.3`.
- Verify the MCP image: `docker run --rm ghcr.io/fastbean-au/hippocampus-mcp:1.2.3 --version` should
  print `v1.2.3`.
- Verify the Homebrew tap updated: the `bump-homebrew` job should have pushed a `hippocampus v1.2.3`
  commit to [`fastbean-au/homebrew-tap`](https://github.com/fastbean-au/homebrew-tap), and
  `brew update && brew install fastbean-au/tap/hippocampus-cli` should install `v1.2.3` (the tap's
  own CI also re-runs `brew style`/`brew audit` on that push). Skip this check if
  `HOMEBREW_TAP_TOKEN` is not configured.
- Confirm the coverage update on Coveralls — it lands from the CI run for the merge to `main`, not
  from the tag push.
- **Check what the family still owes a release** — run `scripts/family-status.py` (with
  `GITHUB_TOKEN=$(gh auth token)` in the environment, to avoid the anonymous rate limit). It reports,
  per repository, the latest release, the service version pinned **at that release** and on `main`,
  and how many commits no release carries; `--check` exits non-zero when anything is outstanding.
  Two satellites tag themselves when a bump lands, so most of the time this should report nothing —
  a gap there means a `release-on-bump` job did not run — re-run **Release on bump** from that
  repository's Actions tab, which derives the tag from the pin again and does the rest — while
  `hippocampus-obsidian` is always a decision rather than a gap. A satellite carrying only its own
  dependency bumps is released by running its bump workflow with the new service tag, which the
  report says when it applies. The same script runs weekly in the `family-status` workflow, which
  keeps one standing issue open while anything is outstanding, so forgetting this check costs a week
  rather than seven releases. **Ask the day after the release, not the minute after:** a satellite's
  bump pull request has to merge before its own release can follow, so asking immediately reports
  the one answer that is guaranteed to be "not yet".
- **If step 7 was answered "yes", deploy the site.** Commit the paragraphs in
  `hippocampus-demo-site`, then `sudo ./showcase/deploy-site.sh` on the host. Writing them and
  shipping them are separate acts and the second is the one that is forgotten: the copy catching the
  site up to 0.43.0 sat committed and unserved for two days, during which the front door still gave
  the instruction the release had invalidated. A commit in that repository changes nothing a visitor
  sees.

## How the version reaches the binary

A git tag only flows into `debug.BuildInfo.Main.Version` when the module is resolved through the Go
proxy — never for a working-tree or Docker build, which would otherwise report `(devel)`/`unknown`.
So the tag is injected explicitly: the `Dockerfile` builds with
`-ldflags "-X main.buildVersion=${VERSION}"`, and `cmd/hippocampus/version.go` prefers that value
over the embedded module version when set. For local `go build`/`go run` without the flag the binary
reports `unknown` plus the VCS revision, which is expected outside a release build.
