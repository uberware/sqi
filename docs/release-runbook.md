# Release Runbook

The maintainer procedure for cutting a versioned `sqi` release. Follow the
steps in order. Each external action has a **Verify:** line; do not continue
past a step until it passes.

Numbering starts at Step 2. Steps 2, 3, 3b, 6b and 7 are one-time setup;
Steps 4-9 are the per-release procedure.

---

## Step 2: Apple signing prerequisites

Before the first release with macOS notarization, create Apple credentials and
add them as GitHub secrets.

**Prerequisites:**
- An active Apple Developer Program membership (individual or organization).
- Every agreement in [App Store Connect → Business](https://appstoreconnect.apple.com/business)
  accepted by the Account Holder. The notary service checks these, not the
  Agreements list on developer.apple.com, and Apple adds new ones there from
  time to time.

**Procedure:**

1. In Xcode / Keychain Access / Apple Developer portal, create a
   **Developer ID Application** certificate. Export it as a `.p12` file and
   choose a strong password; record the password somewhere safe.

2. In [App Store Connect → Users and Access → Keys](https://appstoreconnect.apple.com/access/api),
   create an API key with the **App Manager** role. Download the `.p8` file
   (it can only be downloaded once). Note the **Issuer ID** and **Key ID**
   shown on that page.

3. Add the following GitHub repository secrets
   (`gh secret set` or Settings → Secrets and variables → Actions):

   ```bash
   # Base64-encode the .p12 and .p8 files — no line wrapping
   base64 -i cert.p12 | tr -d '\n' | gh secret set MACOS_CERT_P12_BASE64
   gh secret set MACOS_CERT_PASSWORD   # paste the .p12 export password
   base64 -i AuthKey_KEYID.p8 | tr -d '\n' | gh secret set APPLE_API_KEY_P8_BASE64
   gh secret set APPLE_API_ISSUER_ID   # paste the Issuer ID UUID
   gh secret set APPLE_API_KEY_ID      # paste the Key ID string
   ```

**Verify:** `gh secret list` shows all five secrets:
- `MACOS_CERT_P12_BASE64`
- `MACOS_CERT_PASSWORD`
- `APPLE_API_KEY_P8_BASE64`
- `APPLE_API_ISSUER_ID`
- `APPLE_API_KEY_ID`

---

## Step 3: PyPI trusted publisher

Required once, before `sqi-sdk` can be published to PyPI.

**Procedure:**

1. Log in to [pypi.org](https://pypi.org) as the `uberware` account.

2. If the `sqi-sdk` project does not yet exist on PyPI, create a
   **pending trusted publisher** (no upload needed) via
   Account → Publishing → "Add a new pending publisher":
   - PyPI project name: `sqi-sdk`
   - Owner: `uberware`
   - Repository name: `sqi`
   - Workflow filename: `release.yml`
   - Environment name: *(leave blank)*

   If the project already exists, navigate to the project's Publishing settings
   and add a trusted publisher there with the same values.

3. Set the repository variable that gates the PyPI publish step in the workflow:

   ```bash
   gh variable set PUBLISH_TO_PYPI --body true
   ```

**Verify:** `gh variable list` shows `PUBLISH_TO_PYPI=true`.

---

## Step 3b: sqi-submitter PyPI trusted publisher

The Step 3 procedure for the separate `sqi-submitter` PyPI project (the DCC
submitter package in `clients/submitter/`). Required once, before
`sqi-submitter` can be published to PyPI.

**Procedure:**

1. Log in to [pypi.org](https://pypi.org) as the `uberware` account.

2. If the `sqi-submitter` project does not yet exist on PyPI, claim the name
   with a one-time manual upload built from a local checkout (a pending
   trusted publisher does not reserve the name):

   ```bash
   cd clients/submitter
   python -m pip install --upgrade build twine
   python -m build
   twine upload dist/*   # prompts for a PyPI API token on first upload
   ```

3. Once the project exists (either from the placeholder upload above or
   because it already did), navigate to its Publishing settings and add a
   trusted publisher:
   - PyPI project name: `sqi-submitter`
   - Owner: `uberware`
   - Repository name: `sqi`
   - Workflow filename: `release.yml`
   - Environment name: *(leave blank)*

4. The `PUBLISH_TO_PYPI` repository variable from Step 3 gates both the
   `sqi-sdk` and `sqi-submitter` publish steps in `release.yml`; no separate
   variable is needed.

**Verify:** the `sqi-submitter` project's Publishing page on PyPI lists the
trusted publisher above, and `gh variable list` still shows
`PUBLISH_TO_PYPI=true`.

---

## Step 4: Notarization dry-run via a throwaway tag

Run the full release pipeline on a throwaway `-rc` tag to confirm notarization
works before tagging the real release.

`release.yml` skips the `sqi-sdk` and `sqi-submitter` version checks for tags
containing `-rc` (`if: ${{ !contains(github.ref_name, '-rc') }}`), so the
dry-run tag `v0.0.1-rc.1` needs no `_version.py` bump.

**Procedure:**

1. Ensure the five Apple secrets from Step 2 are set.

2. Push the throwaway tag:

   ```bash
   git tag v0.0.1-rc.1 && git push origin v0.0.1-rc.1
   ```

3. Wait for the Release workflow run to complete on GitHub Actions.

**Verify:**
- The Release workflow run is green.
- The resulting GitHub pre-release (`v0.0.1-rc.1`) contains
  `sqi_Darwin_arm64.tar.gz` and `sqi_Darwin_x86_64.tar.gz` as release assets.
- The **Notarize macOS binaries** step logs `poll state after <n>s: Accepted`
  and a notary log with `"status": "Accepted"` for each binary submitted to
  Apple Notary.
- Multi-arch image is present:
  ```bash
  docker buildx imagetools inspect ghcr.io/uberware/sqi/sqi-worker:v0.0.1-rc.1
  ```
  Expected: manifest list lists both `linux/amd64` and `linux/arm64`.
- No `:v0` image was pushed: a prerelease tag publishes only its own
  `:v0.0.1-rc.1` images (`.goreleaser.yaml`), so the dry-run leaves the
  `:v<major>` tag users pull where the last real release put it.

**Clean up:**

```bash
gh release delete v0.0.1-rc.1 --yes
git push --delete origin v0.0.1-rc.1
git tag -d v0.0.1-rc.1
```

Optionally, delete the `:v0.0.1-rc.1` and `:v0.0.1-rc.1-*` GHCR image tags
via the GitHub Packages UI or `gh` API.

---

## Step 5: Local pre-tag sanity check

Run this on the machine used to cut the release (no Apple credentials needed).
The image builds use `docker buildx`. On macOS with Homebrew's Docker CLI,
install it with `brew install docker-buildx` and make sure
`~/.docker/config.json` lists `/opt/homebrew/lib/docker/cli-plugins` under
`cliPluginsExtraDirs`; `docker buildx version` should then answer.

```bash
goreleaser check
GOVERSION=$(go version | awk '{print $3}') \
  goreleaser release --snapshot --clean --skip=sign,sbom,publish 2>&1 | tail -25
```

**Expected:** the snapshot build completes successfully. Both `sqi-server` and
`sqi-worker` are produced for all six target platforms (`linux/amd64`,
`linux/arm64`, `darwin/amd64`, `darwin/arm64`, `windows/amd64`,
`windows/arm64`). All four Docker image variants build (`-amd64`/`-arm64` per
image). A snapshot builds no manifest lists and takes its version from the
previous tag, so the binaries and image tags name the last release, not
`$VERSION`.

`goreleaser check` printing that `dockers` and `docker_manifests` are being
phased out is a notice, not a failure.

The snapshot's `before` hook rebuilds the web UI, which rewrites the asset
hashes in the tracked `web/dist/index.html`. Restore it so it does not end up in
the changelog commit, and remove the snapshot images if disk space matters:

```bash
git restore web/dist/index.html
docker images --format '{{.Repository}}:{{.Tag}}' \
  | grep '^ghcr.io/uberware/sqi/' | xargs docker rmi
```

---

## Step 6: Cut the real release

Set the target version once, without the leading `v`, and reuse it throughout
the remaining steps:

```bash
VERSION=X.Y.Z
```

**Procedure:**

1. Confirm `clients/python/src/sqi_client/_version.py` reads `$VERSION`:
   ```bash
   grep __version__ clients/python/src/sqi_client/_version.py
   ```

   Also bump and confirm `clients/submitter/src/sqi_submitter/_version.py`.
   It is a separate version from `sqi-sdk`'s and is not updated with it, and
   `release.yml`'s "Check sqi-submitter version matches the tag" step fails the
   release if it does not match the tag:
   ```bash
   grep __version__ clients/submitter/src/sqi_submitter/_version.py
   ```

2. Confirm the `main` branch is green in CI and every change meant for the
   release is merged.

3. Confirm the Apple agreements are current: as the Account Holder, open
   [App Store Connect → Business](https://appstoreconnect.apple.com/business)
   and accept anything marked new, pending or expired. The Agreements page on
   developer.apple.com does not list these. An unaccepted one makes Apple's
   notary service answer `403 FORBIDDEN.REQUIRED_AGREEMENTS_MISSING_OR_EXPIRED`,
   and notarization runs *after* GoReleaser has published the release, so the
   release is left half-finished (see
   [If the Release workflow fails after publishing](#if-the-release-workflow-fails-after-publishing)).

4. Regenerate and commit the changelog so the tag includes a dated section.
   git-cliff generates `CHANGELOG.md` from the Conventional Commit history.
   Make this the last commit before tagging so the section date matches the
   tag date. The release workflow regenerates it for the archives but does not
   commit that copy, so the tracked file must be refreshed here.
   ```bash
   make changelog VERSION=$VERSION      # requires git-cliff; rolls pending commits into a dated $VERSION section
   git add CHANGELOG.md
   git commit -m "chore(release): update changelog for $VERSION"
   git push origin main
   ```
   Review the diff first: the new `## [$VERSION]` section should list the
   commits since the previous tag, grouped by type, with no stray groups. The
   diff should only add lines. git-cliff's warning that some commits were
   skipped due to parse errors refers to non-conventional commits from before
   v0.2.0 and is expected. `main` requires pull requests, so this push relies
   on the maintainer's admin bypass.

5. Tag and push:
   ```bash
   git tag "v$VERSION" && git push origin "v$VERSION"
   ```

6. Wait for the Release workflow to complete.

**Verify:** The GitHub release `v$VERSION` contains:
- Archives: `sqi_Linux_x86_64.tar.gz`, `sqi_Linux_arm64.tar.gz`,
  `sqi_Darwin_x86_64.tar.gz`, `sqi_Darwin_arm64.tar.gz`,
  `sqi_Windows_x86_64.zip`, `sqi_Windows_arm64.zip`
- `checksums.txt` with its cosign signature and certificate
  (`checksums.txt.sig`, `checksums.txt.pem`), and SBOMs (`*.sbom.json`)
- `sqi_sdk-$VERSION-py3-none-any.whl` and `sqi_sdk-$VERSION.tar.gz`
- `sqi_submitter-$VERSION-py3-none-any.whl` and `sqi_submitter-$VERSION.tar.gz`

### If the Release workflow fails after publishing

GoReleaser creates the GitHub release, uploads the archives and pushes the
images before the notarization, Python and PyPI steps run. A failure in any of
those leaves a public release without notarized macOS binaries or Python
packages.

"Re-run failed jobs" alone does not recover it: `.goreleaser.yaml` does not set
`release.replace_existing_artifacts`, so GoReleaser stops at the first asset
the release already has. Instead:

1. Fix the cause (for a notary `403`, the agreement in step 3).
2. Delete the release but keep the tag:
   ```bash
   gh release delete "v$VERSION" --yes
   ```
3. Re-run the failed job, which rebuilds everything, publishes the release
   again and pushes the images again under the same tags:
   ```bash
   gh run rerun <run-id> --failed
   ```

This works only while neither PyPI publish has run. PyPI refuses to accept a
file it already has, and the publish steps do not skip existing files, so a
re-run after `sqi-sdk` was published fails at that step.

---

## Step 6b: Publish reference and testing presets to the preset library

The presets authored in this repo are not part of the GitHub release or the
PyPI packages:

- the forty-five `presets/sqi/*.yaml` reference presets;
- the four `presets/testing/*.yaml` smoke-test presets (test-render and
  test-steps, each in bash + PowerShell).

They are published to the separate `uberware/sqi-presets` repository that
backs the default `preset_library.url` (see `docs/preset-library.md`). The
`publish-presets` job in `.github/workflows/release.yml` does this
automatically: after a successful release on a non-`-rc` tag, it runs
`cmd/presetgen` twice against a checkout of the library repo, once for
`presets/sqi` (the `sqi/` namespace) and once for `presets/testing` under the
`testing/` subdirectory, and pushes only if something changed. `presetgen`
writes only under `v2/`: each preset version goes to
`v2/<namespace>/<name>/<version>.yaml` with its entry in `v2/index.json`. Each
pass keeps every version already published, leaves other namespaces untouched,
and computes each `sha256` over the raw file bytes, so the published index
matches what `sqi-server` verifies on install.

- **Every change to a preset needs a higher `version`.** `presetgen` refuses a
  preset that differs from what is published under its version, and the
  `Preset library` check fails on it before release.
- A preset that needs a newer sqi declares `min_sqi_version: X.Y.Z`.
- A preset removed from the repo stays in the library, because a release tagged on
  an older branch does not have the newest presets. To withdraw one, delete its
  entries from `v2/index.json` and its folder in `uberware/sqi-presets` by hand.
- `presetgen` refuses a preset whose version is lower than a published one, so the
  `publish-presets` job fails, writing nothing, for a tag on a branch older than
  the published presets. Unset `PUBLISH_PRESETS` for that release.
- The files at the root of the library (`index.json`, `sqi/`, `testing/`) serve
  servers older than 0.7.0, and `presetgen` does not write them. An urgent fix
  for those servers is a hand edit in `uberware/sqi-presets`, with the entry's
  `sha256`. Releasing from a 0.6.x tag rewrites those files from the tag, which
  undoes such an edit: unset `PUBLISH_PRESETS` for that release.

**One-time setup** (until it is done, the job is skipped and the release is
unaffected):

1. Create the `uberware/sqi-presets` repository and enable GitHub Pages serving
   from the default branch root, so `https://uberware.github.io/sqi-presets/v2/index.json`
   resolves. It may start empty; the first release populates `v2/`.

2. Create a fine-grained personal access token with **Contents: write** scoped
   to `uberware/sqi-presets`, and add it as a secret on this repo:
   ```bash
   gh secret set SQI_PRESETS_TOKEN   # paste the fine-grained PAT
   ```

3. Enable the publish step:
   ```bash
   gh variable set PUBLISH_PRESETS --body true
   ```
   **Verify:** `gh variable list` shows `PUBLISH_PRESETS=true` and
   `gh secret list` shows `SQI_PRESETS_TOKEN`.

**Manual fallback** (out-of-band publish without a release): from a repo
checkout, against a checkout of the library repo, run and push. Published
versions cannot be changed afterwards, so bump `version` for anything you
publish by hand too:
```bash
go run ./cmd/presetgen -presets presets/sqi -out /path/to/sqi-presets
go run ./cmd/presetgen -presets presets/testing -subdir testing -out /path/to/sqi-presets
( cd /path/to/sqi-presets && git add -A && git commit -m "publish presets" && git push )
```

**Verify:**
- The published index (`https://uberware.github.io/sqi-presets/v2/index.json`)
  lists all forty-five presets under `sqi/` and the four test presets under `testing/`
  with the correct `sha256`.
- In the sqi web UI's Preset Library page, each preset installs successfully
  and its checksum verifies (no 422).

---

## Step 7: Make GHCR packages public

Packages pushed to GHCR start private. Make both public so users can pull
without authenticating.

**Procedure:**

1. Go to https://github.com/orgs/uberware/packages (or the user's Packages page).
2. For `sqi-server`: Package Settings → Change visibility → **Public**.
3. For `sqi-worker`: Package Settings → Change visibility → **Public**.

**Verify (unauthenticated pull):**

```bash
docker logout ghcr.io
docker buildx imagetools inspect ghcr.io/uberware/sqi/sqi-server:v$VERSION
docker buildx imagetools inspect ghcr.io/uberware/sqi/sqi-worker:v$VERSION
```

Expected: each command succeeds and prints a manifest list with both
`linux/amd64` and `linux/arm64` entries.

---

## Step 8: PyPI verification

```bash
python -m pip install --no-cache-dir "sqi-sdk==$VERSION"
python -c "import sqi_client; print(sqi_client.__version__)"
```

Expected output: `$VERSION`.

Also verify `sqi-submitter`:

```bash
python -m pip install --no-cache-dir "sqi-submitter==$VERSION"
python -c "import sqi_submitter; print(sqi_submitter.__version__)"
```

Expected output: `$VERSION`.

---

## Step 9: End-to-end release verification

### Docker Compose path

```bash
curl -LO https://raw.githubusercontent.com/uberware/sqi/v$VERSION/deploy/docker-compose.yml
docker compose -f docker-compose.yml up -d
curl -sf localhost:8080/readyz && echo server-ready
```

Create a farm and queue, then submit the sample job from the repository:

```bash
curl -LO https://raw.githubusercontent.com/uberware/sqi/v$VERSION/docs/examples/hello.json

FARM=$(curl -s -X POST localhost:8080/api/v1/farms \
  -H 'content-type: application/json' -d '{"name":"demo"}' | jq -r .id)

QUEUE=$(curl -s -X POST localhost:8080/api/v1/queues \
  -H 'content-type: application/json' \
  -d "{\"farm_id\":\"$FARM\",\"name\":\"default\"}" | jq -r .id)

JOB=$(curl -s -X POST \
  "localhost:8080/api/v1/jobs?farm_id=$FARM&queue_id=$QUEUE&owner=runbook" \
  -H 'content-type: application/json' \
  --data-binary @hello.json | jq -r .id)

curl -s localhost:8080/api/v1/jobs/$JOB/tasks
```

Expected: the job's tasks reach `succeeded` status and the job `completed`. The
task log in the web UI (http://localhost:8080), or from the API, shows the
greeting from `hello.json`, `Hello from sqi v<version>`, where the version is
the one written in that file at the tag:

```bash
TASK=$(curl -s localhost:8080/api/v1/jobs/$JOB/tasks | jq -r '.items[0].id')
curl -s localhost:8080/api/v1/tasks/$TASK/logs | jq -r '.items[].data'
```

Clean up:

```bash
docker compose -f docker-compose.yml down -v
```

### Binary path — macOS

1. Download and extract the Darwin archive matching your machine's arch:
   ```bash
   # arm64 (Apple Silicon)
   curl -LO https://github.com/uberware/sqi/releases/download/v$VERSION/sqi_Darwin_arm64.tar.gz
   tar -xzf sqi_Darwin_arm64.tar.gz
   ```

2. Launch both binaries:
   ```bash
   ./sqi-server serve &
   ./sqi-worker start &
   ```

3. Check the signature and notarization. A bare command-line binary cannot have
   a notarization ticket stapled to it, so Gatekeeper looks the ticket up
   online, and the local tools report it badly:
   ```bash
   spctl -a -vvv -t exec ./sqi-server
   spctl -a -vvv -t exec ./sqi-worker
   ```
   Expected: `rejected (the code is valid but does not seem to be an app)` with
   `origin=Developer ID Application: Uberware, LLC (TH59DBNN8S)`. The
   `rejected` is `spctl` declining to judge a non-app; the origin line is what
   to check. `syspolicy_check distribution` likewise reports "Notary Ticket
   Missing", meaning nothing is stapled.

   To confirm the notarization itself, look each binary's ticket up the way
   Gatekeeper does, by its code-directory hash:
   ```bash
   for b in sqi-server sqi-worker; do
     cd=$(codesign -dvvv "./$b" 2>&1 | awk -F= '/^CDHash=/{print $2}')
     curl -s -X POST \
       https://api.apple-cloudkit.com/database/1/com.apple.gk.ticket-delivery/production/public/records/lookup \
       -H 'content-type: application/json' \
       -d "{\"records\":[{\"recordName\":\"2/2/$cd\"}]}" \
       | jq -r --arg b "$b" '"\($b): " + (if .records[0].fields.signedTicket then "notarized" else "NO TICKET" end)'
   done
   ```
   Expected: `notarized` for both.

4. Stop both processes when done.

### Binary path — Linux arm64

On an arm64 Linux host:

```bash
curl -LO https://github.com/uberware/sqi/releases/download/v$VERSION/sqi_Linux_arm64.tar.gz
tar -xzf sqi_Linux_arm64.tar.gz
./sqi-server serve &
./sqi-worker start &
```

**Verify:** the worker appears as registered in the web UI or via
`curl -s localhost:8080/api/v1/workers`.

Run the worker as an ordinary user: as root it refuses to start unless given
`--allow-root`. Without an arm64 Linux host, an arm64 container on an Apple
Silicon Mac's Docker (Colima's VM is aarch64) serves; pipe the archive in and
run as a non-root UID:

```bash
cat sqi_Linux_arm64.tar.gz | docker run --rm -i --platform linux/arm64 \
  --user 1000:1000 -w /tmp alpine:3 sh -c '
  tar -xzf -
  ./sqi-server serve >server.log 2>&1 &
  sleep 3
  SQI_WORKER_DATA_DIR=/tmp/worker ./sqi-worker start >worker.log 2>&1 &
  sleep 10
  wget -qO - http://127.0.0.1:8080/api/v1/workers'
```
