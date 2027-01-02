# vidra-core operations guide

Operator runbook for the Go backend: backups, restore, observability surfaces,
and production deployment notes. The end-to-end single-host deployment (TLS proxy,
env matrix, staging→prod promotion) lives in the meta-repo
[`deploy/README.md`](../../deploy/README.md) and
[`.ralph/specs/environments.md`](../.ralph/specs/environments.md); this file is the
backend-specific companion.

## System of record vs derived state

| Store | Role | Backup? |
|-------|------|---------|
| **PostgreSQL** | Durable system of record (users, videos, jobs, moderation, federation). | **Yes — authoritative.** |
| **Media blobs** (local disk / S3) | Uploaded + transcoded media, thumbnails, captions, export archives. The authoritative store. | **Yes — must stay consistent with the DB.** |
| **IPFS pinset** (optional mirror) | Content-addressed *copies* — already-public media on the public node, and (when the private tier is enabled) non-public media on a separate swarm.key'd node. A distribution/replication surface, never authoritative. | **No — re-derivable from the authoritative store via `POST /admin/ipfs/reconcile` (optionally `?network=`).** |
| **Redis** | Cache, rate-limit counters, idempotency keys, view-dedupe, short locks. | **No.** Ephemeral; safe to flush. It is never the source of truth for data that must survive a restart. |

Back up PostgreSQL and media on the **same cadence** so blob references in the DB
resolve after a restore.

## PostgreSQL backup & restore

Custom-format dump (compressed, supports selective/parallel restore):

```bash
# Backup (nightly). Keep e.g. 14 daily + 8 weekly.
docker exec vidra-core-postgres-1 \
  pg_dump -U vidra -Fc vidra > vidra-$(date +%F).dump

# Restore into a fresh/empty database.
docker exec -i vidra-core-postgres-1 \
  pg_restore -U vidra -d vidra --clean --if-exists < vidra-2026-07-03.dump
```

Migrations are forward-only and are applied by the `migrate` compose service (or
`make migrate-up`). They are proven to apply cleanly against **both** an empty DB
and a **populated** one (`TestMigrationsAgainstExistingFixture`,
`internal/store`), so restoring an older dump and letting migrations catch up is
safe.

## Media backup — per storage backend

- **`STORAGE_BACKEND=s3`** (production default): rely on the object store's own
  versioning/replication/lifecycle rules (AWS S3, Backblaze B2, DigitalOcean
  Spaces). Nothing bespoke to run; keep the bucket's retention aligned with the
  DB retention. Credentials (`STORAGE_S3_ACCESS_KEY`/`STORAGE_S3_SECRET_KEY`) are
  secrets — never commit or log them. **If versioning is on, read the next
  section** — on a versioned bucket nothing Vidra deletes is ever reclaimed.
- **`STORAGE_BACKEND=local`** (dev / small single-host): snapshot the media volume
  (`docker volume` or a filesystem snapshot) on the same schedule as the DB dump.

### Versioned buckets need a non-current-version expiry rule

`vidra doctor` reports this under **object retention**. It matters most on
**Backblaze B2, whose buckets are versioned by default** — so the expensive case is
the default case for the cheapest storage target most operators pick.

On a versioned bucket a delete does not free anything. It writes a delete marker
(Backblaze calls it a *hide marker*) and the previous version keeps existing and
keeps billing. That is not an edge case for Vidra; it is the normal path:

| What Vidra deletes | What it costs on a versioned bucket with no expiry rule |
|---|---|
| Resumable-upload chunks under `uploads/<session>/*`, removed once the original is assembled | Every upload is stored twice and billed twice, permanently — a 2 GB upload bills as 4 GB |
| The previous HLS generation, cleared before a re-transcode of the same source | A full extra ladder per re-transcode |
| Everything media garbage collection sweeps | Nothing at all is reclaimed; the sweep is cosmetic |

**Fix:** add a lifecycle rule that expires **non-current** versions. On the S3 API
that is `NoncurrentVersionExpiration`; in Backblaze's own console it is
`daysFromHidingToDeleting`. A few days is plenty — Vidra never reads a superseded
version, so the window only needs to cover "did I just break something and want to
roll the bucket back". Backblaze additionally warns that accumulating many versions
of one object degrades listing and delete performance and can get an account blocked
from uploads.

Example rule (S3 API, whole bucket):

```json
{
  "Rules": [
    {
      "ID": "expire-noncurrent-versions",
      "Status": "Enabled",
      "Filter": { "Prefix": "" },
      "NoncurrentVersionExpiration": { "NoncurrentDays": 7 },
      "AbortIncompleteMultipartUpload": { "DaysAfterInitiation": 1 }
    }
  ]
}
```

`AbortIncompleteMultipartUpload` is worth having alongside it: an upload interrupted
mid-multipart otherwise leaves parts that are billed and do not appear in a normal
object listing.

Turning versioning **off** is the other valid answer, and is what `vidra doctor`
reports as clean. Do that only if the object store is not part of your recovery
story — the DB dump plus the bucket is the whole backup for an S3 deployment, and an
unversioned bucket has no undo.

A rule that exists but is **disabled** does not count, and `vidra doctor` will not
credit it — that is configuration which is not running.

`STORAGE_BACKEND=ipfs` is **not** a valid backend — IPFS is a mirror sidecar, never
authoritative (it is rejected at config load). See the next section.

### Proving the credentials can write — `vidra doctor --write-probe`

Every other object-store check reads. A credential scoped to reads passes all of
them — the bucket answers a `HeadBucket`, the ownership marker reads back, the
lifecycle configuration is legible — and then **fails every upload**. A real
migration was configured with such a key, ran for three minutes, and failed 1,321
avatar uploads with `s3: put "avatars/users/…": not entitled`, one warning per
image, mid-run.

```bash
vidra doctor --write-probe
```

stores a small object under `.vidra/write-probe/<random>` and deletes it again.
The key is outside every swept prefix (so media GC can never see it), is unique
per run (so two probes cannot collide), and is **not** the ownership marker —
writing that is an adoption decision and no diagnostic ever makes one.

It is opt-in because plain `vidra doctor` changes nothing and is meant to stay
that way; the default run says the write path is unproven and names this flag.
Run it after changing storage credentials, and before a migration.

Three outcomes:

| Outcome | Means |
|---|---|
| ✗ *could not be reached* | The store never answered — endpoint, region, egress. Nothing was learned about the credentials |
| ✗ *refused to store an object* | Grant write: `writeFiles` on Backblaze B2 (a `readFiles`-only key does not imply it), `s3:PutObject` elsewhere |
| ⚠ *accepted it, could not delete it* | Grant `deleteFiles` / `s3:DeleteObject`. Uploads work; media GC frees nothing, upload chunks and superseded HLS trees accumulate. The line names the object doctor left behind — remove it by hand |

## Media garbage collection — the job that deletes

Once a day, one instance lists everything stored under the six media prefixes
(`web-videos/`, `thumbnails/`, `storyboards/`, `captions/`, `streaming-playlists/`,
`playlist-thumbnails/`) and **deletes every object no database row references**.
That is how a deleted video's HLS ladder and a superseded original stop billing.
It never lists any other prefix — avatars, banners, upload chunks and the
ownership marker below are owned by other lifecycles and are not enumerated.

The inference it makes is "the database does not reference it, therefore it is
garbage", and that is only true when the database and the store belong to the same
install. Five rails stand between that inference and an irreversible delete.

| Rail | What it does |
|---|---|
| `MEDIA_GC_ENABLED` (default `true`) | `false` means the daily worker is never started. The admin endpoint stays available — the flag governs the unattended delete, not an operator asking for a sweep. Boot-baked: it is not in the admin settings overlay, deliberately |
| Dry-run first | The **first sweep of every process lifetime is a dry run**, and it runs ~5 minutes after boot rather than 24 hours later. A misconfiguration that would delete a library shows up in the log and the audit trail during the deploy that introduced it. Deletion starts from the sweep after that |
| `MEDIA_GC_MAX_ORPHAN_PERCENT` (default `25`) | A destructive sweep that finds more than this share of what it scanned to be orphans deletes **nothing** and says so (`breaker_tripped`). Sweeps of 100 orphans or fewer are exempt whatever the ratio — a nearly-empty store is 100% orphans and that is not news. Every wrong reference set looks the same: a half-restored database, a bucket that is not ours, a migration in flight |
| Bucket-ownership marker | See below. S3 only |
| Storage-migration interlock | While a migration campaign is not `done`/`cancelled`, a destructive sweep is forced to dry-run with `forced_dry_run_reason: storage_migration_active`. During a move the two stores are deliberately out of step, so the reference set describes neither of them completely. An interlock check that cannot be answered counts as "a migration is running". See "Moving the media store" |

### Bucket ownership (`.vidra/owner`)

Point Vidra at a bucket that already holds objects — a colleague's, a previous
install's, the *destination* of a migration in progress — and every object in it
looks like an orphan. So the api records which install owns a store, in an object
at `.vidra/owner` holding that install's identity UUID (migration `0105`,
`instance_identity`; it survives dump-and-restore, which is the point).

At boot the api reads it and resolves one of four states, logged as
`bucket_ownership` and reported on every sweep:

| State | When | Destructive sweep |
|---|---|---|
| `owned` | the marker holds this install's identity | allowed |
| `owned` (marked now) | the api **created** the bucket, or it was **empty** — nobody else's data can be in it, so the marker is written automatically | allowed |
| `unowned` | there is no marker and the bucket is **not** empty | refused — forced dry run |
| `conflict` | the marker holds a **different** install's identity: another Vidra believes this bucket is its own | refused — forced dry run |

`STORAGE_BACKEND=local` is exempt by design (`not-applicable`): a storage root is a
directory this install was pointed at and filled itself, and there is no shared-store
hazard to guard against.

A refusal is never an error. The sweep returns the **full orphan list** with
`forced_dry_run: true` — that list is how an operator works out whose media it is.

**Adopting a bucket.** If the objects really are yours (the usual case: a store
carried over from a previous install, or one restored from a backup), claim it
once as an admin:

```bash
curl -X POST https://<host>/api/v1/admin/media/gc/adopt-bucket \
  -H "Authorization: Bearer $ADMIN_TOKEN"
```

That writes the marker and re-enables deletion from the next sweep. It is audited
(`admin.media.gc.adopt_bucket`). It **overwrites** a marker belonging to another
install, so on a genuinely shared bucket it takes ownership away from the other
one — do not adopt your way out of a `conflict` without first working out what the
other install is.

`vidra doctor` reports both halves: **media GC posture** (Section State, env file
only) says what the knobs currently mean, and **bucket ownership** (Section Reach)
says whether the marker is there, with the adopt command as its fix.

### Reading a sweep

Every sweep is audited as `admin.media.gc` with counts and states and no object
keys, and the daily one logs the same line:

```text
media gc sweep completed mode=dry-run scanned=4210 orphans=39 orphan_percent=0
  deleted=0 breaker_tripped=false bucket_ownership=owned forced_dry_run=false
```

`deleted=0` with `mode=delete` never happens: if nothing was deleted, `mode` is
`dry-run` and one of `forced_dry_run` (ownership) or `breaker_tripped` (ratio) says
why. On a **versioned bucket with no non-current-version expiry rule**, a
successful sweep still reclaims nothing — see the section above; that is a billing
problem the GC cannot solve.

## Content hashes — what `video_files.sha256` means

Every stored media file recorded in `video_files` carries the SHA-256 of its
bytes, computed **in the same pass that uploaded them** — the stream is tee'd
through the hash on its way to the backend, so a hash costs no extra read and
never buffers a video. It is what makes a storage migration verifiable: copy,
compare, then delete the source. Nothing serves it over the API; it is an
operational column.

The column has three states, and the difference matters:

| Value | Meaning |
|---|---|
| *empty* | Not computed yet. Either the row predates the hash-on-Put paths, or its write path could not produce one (a PeerTube import in **reference** mode copies no bytes). **Never read an empty value as "verified"** |
| 64 hex chars | The digest of the object as stored |
| `missing` | The backfill went to read the object and the store said it is not there. The row is a **dangling reference** — a real finding, not a hash |

A **backfill worker** closes the gap on existing libraries: once a minute, on
the leader only, it takes the 25 oldest empty rows, streams each object through
SHA-256, and records the result. It has no enable flag on purpose — it only
reads objects and writes one text column, it cannot delete or rewrite media, and
it *drains*: when everything is hashed it logs

```text
media hash backfill complete: every stored media file carries a content hash or the missing sentinel
```

once and thereafter costs one indexed query per minute that returns nothing.
While it works it logs `media hash backfill progressed scanned=… hashed=…
missing=… failed=…`. A `failed` row is a transient read error (timeout, store
5xx); it stays empty and is retried next tick. A rising `missing` count is the
one worth acting on — those are database rows whose media is gone.

**HLS segments and playlists are deliberately hash-less.** They have no
`video_files` rows at all — a ladder rung is one `video_renditions` row covering
a whole directory of segments — so there is nowhere per-object to record a
digest and nothing that would read one back. Storage migration verifies that
tree object-by-object while it copies it. Consequently a fully-hashed library
says nothing about the integrity of the HLS trees.

## Recovering an upload rejected during a scanner outage

After repairing the fail-closed scanner, check the retained original using its
failed session UUID, creator UUID, current visibility and recorded SHA-256.

```sh
./deploy/compose.sh exec -T api /app/api recover-scan-upload \
  --upload "$upload_id" --owner "$owner_id" --privacy "$privacy" --sha256 "$sha256"
```

The dry run reports the eligible byte count. Add `--apply` to rescan those
bytes with ClamAV and run the normal media, moderation and publication steps.
Repeat the command to see the job state, or view both attempts in Admin Jobs.

Recovery requires the same active creator, channel, visibility and original,
an unexpired session and an audited scanner error. A newer upload or a
moderation hold prevents recovery. For an expired session or deleted draft,
the creator can start a new upload from their own file.

If a previous recovery failed on its first attempt with
`the retained upload is no longer eligible for recovery`, install the corrected
worker and add `--retry-job <job UUID>` to the same dry run. Use the finalize
queue's source job UUID from the original recovery audit event.

The command rechecks the original enrollment, current ownership, moderation,
visibility, file identity, session expiry, object size and subsequent scanner
audit outcomes. If the dry run says `eligible previously declined job`, repeat
it with `--apply`. The worker scans and probes the retained object before the
normal publication or hold decision. The job keeps its attempt counter and
event history, and the retry appends an operator audit event. Repeating the
command reports the job state while it is queued, running or complete.

## Verifying media consistency — `verify-blobs`

The GC sweep enumerates the **store** and looks for objects no row references.
`verify-blobs` is the other direction: it enumerates the **database** and looks
for rows no object backs. Nothing else detects that case — the API just 404s one
video at a time, forever, and you find out from a viewer.

It runs on the api image, like `migrate`, and it only ever reads:

```bash
# The fast pass: one existence check per referenced object.
docker compose -f docker-compose.yml -f docker-compose.prod.yml \
  --env-file env/production.env run --rm api verify-blobs

# Re-read every object that has a recorded digest and compare (reads the whole
# library — give it a real timeout).
… run --rm api verify-blobs --hash --timeout=4h

# Walk every HLS tree through the storage backend instead of trusting that a
# present master manifest implies a present ladder.
… run --rm api verify-blobs --deep

# One JSON document instead of the summary.
… run --rm api verify-blobs --json
```

It runs on the **api** service, not the `migrate` one-shot: the migrator is
given `DATABASE_URL` and nothing else, and this needs the whole `STORAGE_*` set
to know which bucket or directory to ask.

| Exit | Meaning |
|---|---|
| `0` | The database and the store agree |
| `3` | They do not — objects are missing, corrupt, hollow (`--deep`), or unreadable |
| `1` | The check could not be made: the database or the bucket was unreachable, the configuration is unusable, or the run timed out |

`3` and `1` are deliberately different. A restore has to be able to tell "I
verified and it is wrong" from "I could not verify" — and it continues in both
cases, because a restore that aborted here would leave the site down over a
media problem that not booting does not fix.

**What it checks.** Every `storage_key` the database holds: `video_files`
(originals, thumbnails, storyboards, webm alternates), captions, avatars and
banners for users and channels, the instance's own images, account-export
archives, DM attachments, the reconstructed playlist covers, and each streaming
playlist's master manifest. The key derivation is shared with the GC sweep
(`mediagc.ListReferences`) so the two can never drift into disagreeing about
what the database references.

**The three classes it reports separately**, because they have different causes:

- **MISSING** — a row references an object the store does not have, and nothing
  had recorded that before this run. The finding that matters most.
- **MISMATCHED** (`--hash` only) — the object is there and its bytes no longer
  hash to what was written. Corruption, not absence.
- **known missing** — rows whose `sha256` is the backfill's `missing` sentinel
  and whose object is indeed absent. Reported in full every run, but they do
  **not** set exit 3: they were already dangling when the dump was taken, and a
  post-restore check that can never go green is one operators stop reading.
  (A sentinel row whose object *is* there is reported as `sentinel stale` — the
  object came back and the backfill will never revisit that row.)

**When to run it.**

- **After every restore** — `deploy/restore.sh` runs the fast pass automatically
  between the migrators and `up -d`, and never blocks on it. A dump is taken at
  time T and the bucket is whatever it is at T+n; the two stop being a matched
  pair the moment they are restored separately.
- **With `--hash`, after a hardware or provider incident**, after a bucket-level
  restore, or on a schedule you are willing to pay the reads for. It is the only
  mode that detects corruption; the fast pass deliberately reads no bytes.
- **With `--deep`, after anything that touched the object store wholesale.** A
  partial restore that brought back one small text file per video and none of
  the segments passes the fast pass with a clean bill of health and plays
  nothing.
- **Not during a storage migration.** The two stores are deliberately out of
  step then; the command says so in its output and in the JSON
  (`storage_migration_active`), and `vidra doctor`'s **storage migration** check
  reports the same fact before you start.

There is no repair mode, deliberately. Every plausible repair — delete the row,
re-derive the object — destroys information, and the only party who can say
which of the two stores is the stale one is the operator who knows what
happened.

### Leftover `.vidra-put-*.tmp` files (local storage)

Local storage writes each object to a `.vidra-put-<random>.tmp` file beside its
destination and renames it into place, so a failed or cancelled write never
damages the object it was replacing. A write that fails cleans up after itself;
a process killed mid-write (OOM kill, power loss) cannot, and its temp file
stays. Listings, media GC and store migrations all skip the name on purpose,
because a temp file may be a write in flight; instead the daily media-GC pass
(run by the leader) removes any such file that has not been written to for 24
hours, matching the exact name `.vidra-put-<16 lowercase hex>.tmp` and nothing
else. This sweep only runs where the media-GC worker does, so it is gated by
`MEDIA_GC_ENABLED`. It deliberately bypasses the GC's first-tick dry run and
its ownership and orphan-ratio rails: it is age-bounded and name-exact, and the
names it matches are never objects. It sweeps the primary local backend only; a
local `STORAGE_MIGRATION_TARGET` is not swept. A symlinked `STORAGE_LOCAL_ROOT`
is followed; unreadable subdirectories are skipped and logged. With
the api and workers stopped, any `.vidra-put-*.tmp` under the storage root is
safe to delete by hand sooner.

## Shrinking images stored before normalisation — `normalize-images`

Every image stored since upload-time normalisation landed is decoded, bounded
and re-encoded as a clean JPEG or PNG. Images stored **before** that are still
whatever was uploaded: multi-megabyte avatars, 3000 px posters, EXIF (GPS
included) still inside. `normalize-images` is the one-time pass that brings
those into line. It is a subcommand of the api binary, like `verify-blobs`, and
needs the same environment (database and the whole `STORAGE_*` set):

```
docker compose run --rm api normalize-images                      # dry run: reports, changes nothing
docker compose run --rm api normalize-images --apply --limit 100  # write, a bounded batch first
```

**Run the dry run first.** It is the default; nothing is written without
`--apply`. It does decode every candidate (that is how it can estimate), so it
costs the same CPU as the real run, but it writes no object and no row. The
report counts, per class (avatar, banner, logo, poster, cover): candidates
examined, would-shrink, already-fine, repaired, errors, bytes saved, and every
skip by reason.

What it covers: user and channel avatars/banners, the instance's own avatar,
banner and logo slots, video posters, playlist covers. It never touches video,
audio, captions, storyboards, or anything that is not a still image.

Flags: `--apply`, `--limit N`, `--class avatar,banner,logo,poster,cover`,
`--concurrency 1-4` (default 1; keep it at 1 — every decode shares one process
memory budget, so more workers mostly queue), `--timeout` (default 6h; each
single storage call is separately bounded to 2 minutes),
`--ipfs-mirror-acknowledged` (see Caches).

`--limit` counts images **across sources, in source order** (user and channel
images, then instance branding, then posters, then playlist covers), so a
limited run only ever reaches the first sources. Stage a rollout with
`--class`, not with `--limit` alone.

**Before `--apply`** (it rewrites real users' images):

1. Take a database backup.
2. Keep a copy of the image prefixes (`avatars/`, `banners/`, `logos/`,
   `thumbnails/`, `playlist-thumbnails/`), or know that bucket versioning is on
   (and that it keeps old bytes — including the EXIF this pass exists to
   remove). Rewritten same-key objects cannot be recovered otherwise.
3. Run off-peak: there is no lock shared with the upload path (see
   Crash and interruption).
4. Dry-run first and read the report. Note a dry-run **cannot detect missing
   write permission** on the store; the small apply below is the permission
   test.
5. Apply a small batch: `--apply --class avatar --limit 20`.
6. Dry-run again: everything you rewrote must now report `already-fine`.
7. Then widen, class by class.

**What "already fine" means.** A JPEG or PNG within its class bound whose
container holds nothing but pixel data (no EXIF/APPn/COM segment, no ancillary
PNG chunk, nothing after the end marker) is what this server's own encoder
writes. It is skipped, so a second run does nothing to finished images and
no ledger table is needed. An in-bound JPEG that still carries metadata, and
any WebP, is re-encoded. An image kept as `not_smaller` stays exactly as it is, so it
keeps its metadata and is decoded again on **every** run (it costs CPU each
time and is never marked done).

**What it will not do — each is counted as a skip, with the original left
exactly as it was:** an image it cannot decode, an animated WebP, one over the
decode budget or the 128 MiB read ceiling, one whose re-encode would not be
smaller (an image is never made bigger unless it was over its bound), a row
whose object is missing (run `verify-blobs`), a row a user replaced while the
run worked, and any row whose storage key is not the slot's own deterministic
key (a reference-mode import points into an archive; rewriting that object
would rewrite the archive). It never deletes an object until the row no longer
references it.

**Caches.** User/channel/instance rows get a new `updated_at`; a poster row gets
a new `sha256`, which is its `?v=` cache version, so clients and edges ask
again. Instance branding is announced to the other api replicas through the
settings version **right after each instance image is swapped**, and the old
object is deleted only after that announcement succeeded (a failed
announcement keeps the old object and is retried at the end of the run). The
bare, unversioned URLs refresh as their (short) cache lifetime expires.
**No CDN purge is issued**: purge the affected paths by hand if you need the
old bytes gone at once.

**The IPFS mirror is NOT told.** The upload path calls the mirror's
replaced-image hooks; this command does not, and the mirror's reconciliation
only re-arms pins that FAILED, so a rewritten image stays pinned under its old
bytes and CID. With the mirror enabled in config, `--apply` therefore refuses
to run unless you pass `--ipfs-mirror-acknowledged` (a dry run is always
allowed). Passing it means you accept that the mirror keeps the old bytes until
those images are re-armed some other way.

**Leftover objects.** When an image's extension changes (`.jpg` to `.png`) the
old object is deleted once the row no longer references it: the row is
re-read just before the delete, and an old key the row points back at (the
user uploaded again in the old format) is live and is kept. If the row cannot
be re-read, or the delete fails, the old key is logged at warn (`old_key=`),
counted in the summary
(`LEFTOVER OBJECTS`) and listed there (first 20). **Nothing sweeps them:**
media GC only covers web-videos, thumbnails, storyboards, captions, streaming
playlists and playlist thumbnails; avatars, banners and logos are never
collected. Delete them by hand.

**Crash and interruption.** `SIGINT`/`SIGTERM` stop it between images: the one
in flight finishes, a summary prints, the exit code is 1, and re-running
continues. Order per image is: re-check the row, re-hash the stored object
against the bytes that were decoded, write the object, compare-and-swap the
row, announce (instance branding), delete the superseded object (only when
the extension changed). A crash after the write with an unchanged key leaves
new bytes under the old size/hash: the next run recognises a clean image whose
row disagrees and repairs the row (`repaired` in the report). A crash after
the write with a changed key leaves an unreferenced object, and a crash after
the swap leaves the old object orphaned (a leftover, above). Neither affects
what viewers see.

If a user replaces the image while the run works, the row compare-and-swap or
the byte re-hash notices and the image is skipped as `row_changed` with
nothing written; a failed swap never deletes the object at the new key unless
the row is re-read and provably does not reference it. **Remaining window:**
the few milliseconds between the re-hash and the object write. There is no
lock shared with the upload path, so a same-key upload landing exactly then is
overwritten by the re-encode of the old bytes. The same holds for the
superseded object: an upload in the old format landing in the few milliseconds
between the row re-read and the delete loses its object. Run off-peak.

Exit code: 0 when the run finished, 1 on an operational failure (unreachable
database or store, a failed write) or an interruption. Skips never fail the run.

## Moving the media store

Local disk → S3, one bucket → another, one provider → another. A **storage
migration campaign** copies every object into the destination, proves each copy
by reading it back out and re-hashing it there, and only deletes the originals
after you have been live on the new store for a grace period. Viewers see
nothing: during the move the API reads from **both** stores.

**Object keys never change.** A move copies each object to the same key, so
`media_ipfs_pins` (whose primary key *is* a storage key) and every
`video_files.storage_key` keep pointing at the right bytes. **The IPFS pin
ledger is not touched and does not need migrating.**

### 1. Point at the destination

Set the target beside your existing `STORAGE_*` block — same shape, prefixed:

```bash
STORAGE_MIGRATION_TARGET_BACKEND=s3            # "" (default) = feature off
STORAGE_MIGRATION_TARGET_S3_ENDPOINT=nyc3.digitaloceanspaces.com
STORAGE_MIGRATION_TARGET_S3_REGION=nyc3
STORAGE_MIGRATION_TARGET_S3_BUCKET=example-video-media
STORAGE_MIGRATION_TARGET_S3_ACCESS_KEY=...     # SECRET
STORAGE_MIGRATION_TARGET_S3_SECRET_KEY=...     # SECRET
STORAGE_MIGRATION_TARGET_S3_USE_SSL=true
STORAGE_MIGRATION_TARGET_S3_FORCE_PATH_STYLE=false
STORAGE_MIGRATION_GRACE_HOURS=168              # a week; the undo window
```

(Or `STORAGE_MIGRATION_TARGET_BACKEND=local` +
`STORAGE_MIGRATION_TARGET_LOCAL_ROOT=/srv/new-media`.) Restart. The api refuses
to boot if the target resolves to the same store as `STORAGE_*`, and logs
`storage migration target configured` with the endpoint and bucket — never the
keys.

### 2. Start it

```bash
curl -sX POST -H "Authorization: Bearer $ADMIN" \
  https://videos.example/api/v1/admin/storage/migrations
```

At most one campaign runs at a time (409 otherwise; 503 when no target is
configured). Watch it in **Admin → Jobs**: the campaign appears as a
`storage_migrations` run whose *stage* is its phase and whose percentage is
`objects_done / objects_total`, and the per-object queue appears as
`storage_migration_objects`. Or poll:

```bash
curl -s -H "Authorization: Bearer $ADMIN" \
  https://videos.example/api/v1/admin/storage/migrations/$ID | jq
```

The copy worker runs **on every instance** (leases make that safe), so more
instances copy faster. The phases:

| State | What is happening |
|---|---|
| `enumerating` | Listing every object in the source |
| `copying` | Objects are being copied and verified |
| `synced` | Everything is verified in the destination and a delta pass found nothing new — **cut over from here** |
| `paused` | Not claiming objects. `paused_reason` says why and `resume_state` says where a resume lands |
| `aborting` | Cancelled, and removing the copies it had already written to the destination |
| `cutover` | You swapped the environment; the grace clock is running |
| `deleting_source` | Removing the old store's copies |
| `done` | Finished |

Uploads that land **during** the move are picked up by the delta pass, so
`synced` keeps meaning "the two stores match" on a live instance.

### 2a. Driving it — Admin → Infrastructure, or the API

Everything below is on the **Storage** panel of Admin → Infrastructure, and each
one is an `admin`-only, audited `POST` under
`/api/v1/admin/storage/migrations/{id}/…`. Every one answers a **409 naming the
campaign's actual state** when the transition is not legal, because the
commonest cause of pressing the wrong one is a page that has gone stale.

| | What it does |
|---|---|
| `POST /admin/storage/migrations` with `{"dry_run": true}` | Answers what a move **would** copy — both store identities, the object count, the byte total — and creates nothing. There is nothing to cancel if you decide against it |
| `…/{id}/pause` · `…/{id}/resume` | Stops and restarts the copy workers. Nothing is undone and nothing is deleted; the ledger stands where it is. Legal from `enumerating`/`copying`/`synced` |
| `…/{id}/abort` | Cancels. By default the copies already on the destination **stay** — they are byte-identical objects under identical keys, inert until a later campaign re-verifies them |
| `…/{id}/abort` with `{"clean_destination": true, "confirm": "PURGE"}` | Cancels **and removes** those copies, batch by batch, before the campaign reaches `cancelled`. The source is untouched throughout. Refused after cutover, where the destination is the store you are serving from |
| `…/{id}/switch` | Records a cutover you have **already performed** in the environment (see step 3), instead of waiting up to a minute for the sweep to notice. It cannot perform one; when the swap has not taken effect in the process you asked, it says so |
| `…/{id}/release` | Ends the grace window early and starts deleting the old store. This is the act that makes the move irreversible, so it is a **separate** step from the switch, and it is refused while any object is still only in the source |

**A destination that stops accepting writes pauses the campaign — it does not
take the instance down.** If the target bucket's credential is rotated or
narrowed mid-move, the api and the workers keep running and keep serving every
read; the `storage` component of `/readyz` and the admin status page report
`degraded` with the refusal class, and the campaign parks in `paused` with
`paused_reason: target_write_denied`. It **resumes on its own** within five
minutes of the target accepting writes again — the write probe's interval — so
there is usually nothing to press. (An instance that cannot write to the store
it *serves from* is a different matter and still refuses to boot.)

**Objects that are failing are visible before they dead-letter.**
`objects_failed` counts only objects whose whole retry budget is spent, so it
stays at zero for a while even when everything is being refused. The
single-campaign view carries a `failures` breakdown by category, splitting
**retrying** from **given up on**; the admin page renders it as a table. A
campaign whose progress has stalled will say why there.

### 3. Cut over — swap BOTH environment sets

This is the step that matters. When the campaign reads `synced` and its
`objects.pending` / `objects.copying` are zero, **swap the two blocks**:
`STORAGE_*` now describes the NEW store, and `STORAGE_MIGRATION_TARGET_*`
describes the **OLD** one. Restart.

That swap is not bookkeeping. It is how the api learns the cutover happened (it
compares the identity of the backends it is holding against the ones the
campaign recorded) **and** it is what gives the delete-source step a handle on
the store it is about to empty. If you swap only `STORAGE_*`, the campaign
stalls with an explanation in `last_error` and **nothing is deleted** — which is
the correct outcome, not a bug to work around.

While the campaign is not `done`/`cancelled`, serving reads go through a
dual-read view: an object missing from the new store is fetched from the old
one. Writes only ever go to the store you are configured to serve from.

You can also record the swap explicitly rather than waiting for the sweep to
observe it — `POST …/{id}/switch`, which either stamps `observed_cutover_at` at
once or tells you the process you asked is still serving from the source, which
means the swap did not take or only half of it did.

### 4. Grace, then automatic deletion

`observed_cutover_at` is stamped the first time the api sees itself serving from
the destination, and is never moved by a restart. After
`STORAGE_MIGRATION_GRACE_HOURS` the campaign deletes the source copies in
batches and finishes. **Until then, reverting is a restart** — swap the
environment back and the old store is still complete.

Deletion refuses to run unless every object is accounted for, and refuses unless
the handle it is about to delete through is the campaign's recorded source.

To end the grace window **early**, use `POST …/{id}/release` rather than editing
`STORAGE_MIGRATION_GRACE_HOURS` and restarting: it is one operator decision
rather than a config change made to express one, and it re-checks that every
object is accounted for before it opens the delete phase.

**`cutover` → `done` takes about three minutes, even at
`STORAGE_MIGRATION_GRACE_HOURS=0`.** The state machine advances one step per
sweep tick and the sweep ticks once a minute: `cutover` → `deleting_source` →
(delete a batch) → `done`. A campaign that has sat at `cutover` for two minutes
after a zero-grace restart is on schedule, not stalled. With a real grace window
the wait is that window plus the same three ticks, and a library big enough to
need more than one delete batch (200 objects) takes one further tick per batch.

**Completing the campaign claims the destination store for this install.** The
last thing a `done` transition does is write the `.vidra/owner` marker into the
store it just filled, with this install's identity — see "Bucket ownership"
above. That write exists because nothing else would do it: boot-time claiming
only claims a bucket the api *created* or found *empty*, and a bucket a
migration filled is neither, so without it a completed move would leave media
GC permanently and silently non-destructive on your new bucket. It **never**
overwrites a marker that is already there and says something else — that is the
shared-bucket case, and it is logged loudly and left alone. Campaigns that
finished before this behaviour existed need the manual fallback once:

```bash
curl -X POST https://videos.example/api/v1/admin/media/gc/adopt-bucket \
  -H "Authorization: Bearer $ADMIN_TOKEN"
```

`vidra doctor`'s **bucket ownership** check is how you confirm either way.

### 5. Unconfigure the target

**A finished migration is not finished until you remove the target block.** Once
the campaign reads `done`, delete (or blank) every `STORAGE_MIGRATION_TARGET_*`
line and `STORAGE_MIGRATION_GRACE_HOURS`, and restart. `STORAGE_*` — which now
names the new store — is all that should be left.

This is not tidiness. **While a migration target is configured, direct delivery
stays disabled**, whatever `delivery_presign_enabled` says: during dual-read an
object may be in either store and a URL signed against the wrong one is a 404
the API can no longer rescue, so the capability is refused at boot. The boot log
says which state you are in (`direct object delivery available` / `… disabled
while a storage migration target is configured`). Leaving a completed campaign's
target in the environment therefore costs you every byte of egress the API would
otherwise have handed straight to the object store. Configuring a target also
keeps a second backend built and its workers ticking for no reason.

### Rolling back

- **Before cutover:** `POST /api/v1/admin/storage/migrations/$ID/cancel`. Nothing
  about what you serve has changed. Objects already copied stay in the
  destination — byte-identical copies under identical keys, inert until some
  future campaign re-verifies them. Clean up the destination bucket by hand if
  you want to.
- **After cutover, inside the grace window:** swap the environment back and
  restart, then cancel.
- **After the source has been deleted:** it is a restore, not a rollback. That is
  what the grace period is for.

### Media GC is interlocked

While any campaign is not `done` or `cancelled`, destructive media garbage
collection is **forced to dry-run** — `POST /admin/media/gc` and the daily sweep
both report `forced_dry_run: true` with
`forced_dry_run_reason: storage_migration_active`. During a move the two stores
are deliberately out of step, so "no database row references this object" stops
being evidence about either of them. If the interlock check itself cannot be
answered, it is treated as "a migration is running". Finish or cancel the
campaign to release it.

### Failures

A dead-lettered object shows in `objects_failed` and in the admin jobs
failures list, with a category and never a storage key:

| `last_error` | Meaning |
|---|---|
| `source object missing` | The source listed the key and then did not have it. A dangling object; nothing to copy |
| `verification failed: …` | The bytes read back out of the destination are not the bytes that were written. The destination store is lying; do not cut over |
| `the source object does not match the sha256 recorded for this file` | The copy was faithful — the **source** no longer matches its `video_files` row. Pre-existing corruption, surfaced before you delete the only other copy |
| `copy failed repeatedly; giving up on this object` | Five transient failures. Check the destination's reachability and start a fresh campaign |

Failed objects do not block a campaign from reaching `synced` — they are a
reported fact for you to decide about. They **do** mean the destination is not a
complete copy, so read `objects_failed` before you cut over.

## Streaming format — CMAF, and how to go back

New transcodes package **CMAF/fMP4**: one set of segments under
`streaming-playlists/<video-id>[/rN]/cmaf/`, addressed by *both* manifests.

| URL | What it is |
| --- | --- |
| `/api/v1/videos/{id}/hls/master.m3u8` | HLS multivariant playlist (unchanged address) |
| `/api/v1/videos/{id}/hls/cmaf/stream.mpd` | **MPEG-DASH manifest** — the canonical DASH URL |
| `/api/v1/videos/{id}/hls/cmaf/<file>` | The shared segments and per-representation playlists both manifests point at |

The two manifests name the **same files**. DASH therefore costs no extra storage
and no extra encode — that is the entire reason for the format change. Both
manifests carry the same authorization gate as every other media route.

`TRANSCODING_PACKAGER` selects the format:

| Value | Result |
| --- | --- |
| `cmaf` *(default)* | Shared CMAF segments, HLS **and** DASH |
| `ts` | The legacy MPEG-TS segments, HLS only |

**Rolling back is config-only.** Set `TRANSCODING_PACKAGER=ts` and restart. It
changes what *new* transcodes produce and nothing else:

* every video records the format its own tree was written in
  (`streaming_playlists.format`), so already-packaged CMAF videos keep playing —
  their master playlist, segments and DASH manifest are untouched;
* nothing is re-encoded, and there is deliberately **no** job that re-packages
  the back catalogue in either direction;
* the reverse switch (`ts` → `cmaf`) behaves the same way.

A video only changes format when it is transcoded again — a replacement upload or
a manual re-transcode — at which point it is written whole in whichever format is
configured then, and the DB row is swapped to the new tree atomically.

Two things to know before switching:

* **Old players.** A CMAF video's HLS master is `#EXT-X-VERSION:7` with fMP4
  segments. Every current browser and iOS/tvOS 10+ handles it; genuinely ancient
  HLS clients that only understand MPEG-TS do not. If you support such clients,
  stay on `ts`.
* **Direct delivery and CDNs.** The new object suffixes are `.m4s` (segments),
  `.mp4` (init segments) and `.mpd` (manifest). A CDN or bucket policy that
  allow-lists suffixes needs `.m4s` and `.mpd` added.

## Extra video codecs — HEVC and AV1

By default a transcode encodes each ladder rung once, in **H.264**. That is the
compatibility floor: every browser, every phone, every set-top box can play it,
and it is also what the progressive downloads, the `/download` web videos, the
audio-only extraction and the scrubbing thumbnails are made from. It is always
emitted and there is no setting that turns it off.

Two settings add a **second and third encoding of the same rungs** to the same
CMAF tree:

| Setting | Encoder | Bitrate vs H.264 | Plays on |
| --- | --- | --- | --- |
| `TRANSCODING_HEVC_ENABLED` | `libx265` | ~65% (a 35% cut) | Safari (macOS/iOS/tvOS), Edge and Chrome on hardware that decodes it, most 2016+ smart TVs. **Not** desktop Firefox |
| `TRANSCODING_AV1_ENABLED` | `libsvtav1` | ~55% (a 45% cut) | Chrome/Edge 70+, Firefox 67+, Safari 17+ on capable hardware |

Both default to `false`. With both off, a transcode produces byte-for-byte the
H.264 ladder it always produced.

**What "the same tree" means.** There is no second encode pass and no second set
of segments to manage. The one ffmpeg invocation that already decodes the source
once and scales it once grows extra encoders; the shared segment directory grows
extra representations. In the manifests:

* the **MPD** gains one video `AdaptationSet` per codec (a set is what a player
  switches *within*, so codecs are never mixed inside one), plus the same single
  audio set — audio is still encoded and stored **once** for the whole tree;
* the **HLS master** gains a variant per codec per rung, each carrying a `SCORE`
  and an `AVERAGE-BANDWIDTH`.

Trick-play, the progressive downloads and the audio file stay H.264-only.

### How a client picks the codec

This is worth knowing before you turn anything on, because the two intuitive
answers are both wrong.

**It is not the order of the manifest.** hls.js (1.6) re-sorts every variant on
load — by height, then by its own codec preference — and partitions them into
codec sets its adaptive-bitrate logic never switches between. Manifest order
survives only as the seed for the first bandwidth estimate. Vidra still writes
H.264 first, because it is deterministic and because a hand-rolled client that
takes the first variant it understands should land on the universally playable
one, but nothing about correctness depends on it.

**It is `SCORE`, for Apple clients.** Without a `SCORE` attribute, AVFoundation's
selection is close to "the highest `BANDWIDTH` it can play" — and because an
efficient codec *declares less*, that picks H.264 and inverts the whole point of
emitting HEVC. Vidra writes a `SCORE` on every variant: the rung's rank dominates
(720p always outranks 480p, whatever the codec) and the codec breaks the tie,
preferring HEVC, then AV1, then H.264. HEVC ranks above AV1 deliberately: on
Apple hardware HEVC is hardware-decoded essentially everywhere, while AV1
hardware decode arrived only with the A17 Pro and M3, and a software AV1 decode
that outranked a hardware HEVC one would cost battery and drop frames to save
bytes the device was not short of.

**`BANDWIDTH` is a peak, `AVERAGE-BANDWIDTH` is the truth.** `BANDWIDTH` is
derived from the rung's budget, which every codec's rate control genuinely bounds;
`AVERAGE-BANDWIDTH` is computed from the bytes the tree actually stored. The gap
between them is large for AV1 and that is the point — it is rate-capped at the
budget but encodes to a quality target underneath it, so easy content costs a
fraction of the ceiling.

### What it costs

Measured end to end on a 720p/480p/360p ladder, one codec against three:

| | 1 codec (default) | 3 codecs | |
| --- | --- | --- | --- |
| ffmpeg invocations | 9 | 9 | **unchanged** |
| source decode passes | 2 | 2 | **unchanged** |
| wall-clock time | 1.0x | **3.95x** | encoding is the cost |
| segment bytes | 1.0x | **1.96x** | |
| objects stored | 31 | 55 (**1.77x**) | |
| whole stored tree | 1.0x | 1.30x | downloads dominate and stay H.264 |

The strength first: adding codecs does **not** add ffmpeg runs or source decodes.
The one ladder pass already decodes once and scales each rung once, and the extra
codecs are extra encoders reading the same scaled frames.

The costs, honestly:

* **CPU is the real bill.** Nearly 4x the wall-clock time per video, permanently.
  A backlog that used to clear overnight will not.
* **Objects roughly double.** On a versioned bucket that is ~2x the `PUT`
  requests as well as the bytes, and every future delete leaves twice as many
  markers. Check your provider's request pricing, not just its storage pricing.
* **Scratch is not automatically sized for it.** `TRANSCODING_MIN_FREE_SCRATCH_MB`
  is an *absolute floor*, not a per-job estimate — the worker refuses new jobs
  below it and otherwise assumes the job will fit. A three-codec ladder writes
  roughly twice the segment bytes of a one-codec one before anything is uploaded,
  so raise that floor when you enable this. (`TRANSCODING_STREAM_OUTPUT=true`
  avoids the question entirely by streaming segments straight to the object
  store.)
* **`transcoding_threads` is a per-encoder floor, not a cap.** The job's budget is
  divided across the encoders running concurrently, but never below one thread
  each — so three codecs across four rungs will ask for twelve threads however
  small the setting is.

**Two hard boot failures, on purpose.** Both are settings whose failure mode is
otherwise invisible — the site comes up, videos transcode, and the smaller
deliveries the operator paid CPU for silently never appear:

* **`TRANSCODING_PACKAGER=ts` with either codec on.** MPEG-TS is the frozen
  rollback path; a variant there is a rendition *directory* named for its height,
  so there is nowhere to put a second encoding of that height, and multi-codec
  MPEG-TS masters are deliberately not built. Rolling the packager back to `ts`
  therefore means turning these off too.
* **An ffmpeg without the encoder.** The shipped image has `libx265` and
  `libsvtav1`; a host binary or a slimmed image may not. The api probes
  `ffmpeg -encoders` at boot and refuses to start, naming the encoder and the
  setting. `vidra doctor` reports the same thing (the **video encoders** check)
  against the api container's ffmpeg, so a deploy can be checked before it is
  rolled out.

**Turning them off is config-only**, exactly like the packager rollback: it
changes what *new* transcodes produce, already-packaged multi-codec trees keep
serving every representation they have, and nothing is re-encoded. There is no
back-catalogue job in either direction.

## Hardware transcoding — encoding on a GPU

By default every rung is encoded by a **software** encoder (`libx264`, and
`libx265`/`libsvtav1` when the extra codecs are on). That needs no device, no
driver and no special image, works identically on every host, and is what the
ladder's bitrate budgets were tuned against. It is also the slowest option: an
encode is the only part of this pipeline that scales with CPU alone.

`TRANSCODING_HW` moves the **H.264** rungs — and the HEVC ones, when
`TRANSCODING_HEVC_ENABLED=true` — onto a hardware encoder.

| `TRANSCODING_HW` | Encoders | Where it runs | In the shipped image? |
| --- | --- | --- | --- |
| `off` *(default)* | `libx264` / `libx265` | anywhere | yes |
| `vaapi` | `h264_vaapi`, `hevc_vaapi` | Linux, via a DRM render node | **yes** |
| `qsv` | `h264_qsv`, `hevc_qsv` | Linux, Intel GPU + oneVPL runtime | no — needs a rebuilt ffmpeg |
| `nvenc` | `h264_nvenc`, `hevc_nvenc` | Linux, NVIDIA GPU + container runtime | no — needs a rebuilt ffmpeg |
| `videotoolbox` | `h264_videotoolbox`, `hevc_videotoolbox` | macOS only | n/a — unreachable from a Linux container |

The "in the shipped image" column is measured, not assumed: the image's ffmpeg
(Alpine 3.24, ffmpeg 8.1.2) carries `h264_vaapi`, `hevc_vaapi`, `av1_vaapi`, the
Vulkan encoders and the v4l2m2m wrappers, and carries **no** `*_qsv` and **no**
`*_nvenc`. On a stock deployment, `vaapi` is the only backend that can succeed.

### There is no `auto`, and that is the design

Whether a backend works is a property of the **host**, not of the build. The same
image runs on a droplet with no GPU, on a server whose `/dev/dri` was never mapped
into the container, and on a GPU instance. A pipeline that selected an encoder by
looking around would re-tune a whole deployment's picture quality the first time a
device node appeared, moved or vanished — on a kernel upgrade, a hypervisor
migration, or a compose edit made for an unrelated reason.

So hardware is opt-in **by name**, and the tooling makes the opt-in easy instead:

* `vidra doctor` has a **hardware transcode** check. It reports which backends
  look usable against the *api container's* ffmpeg and this host's devices, and it
  never fails — a deployment with no GPU is not misconfigured.
* `vidra setup` prints the same offer as an informational line when it can be sure
  (it can only ask the *host's* ffmpeg, so on a fresh install it usually stays
  quiet and points at `doctor`).

### Giving the container the GPU

The environment variable is not enough. `vaapi` and `qsv` read a DRM render node,
and a container only has one if it is mapped in. `docker-compose.yml` carries
commented-out exemplars on the `api` service; uncomment the one you need.

```yaml
# vaapi / qsv
devices:
  - "/dev/dri:/dev/dri"
group_add:
  - "44"    # video  — check with `getent group video` on the host
  - "104"   # render — check with `getent group render` on the host
```

```yaml
# nvenc — needs nvidia-container-toolkit on the host
deploy:
  resources:
    reservations:
      devices:
        - driver: nvidia
          count: 1
          capabilities: ["gpu", "video"]
```

`TRANSCODING_HW_DEVICE` overrides the render node (default
`/dev/dri/renderD128`). Set it only on a host with more than one GPU — an iGPU
beside a discrete card gets `renderD129` too, and "the first one" is not a
preference the pipeline can hold on your behalf. It must stay **empty** for
`videotoolbox` and `nvenc`, which name no device; the api refuses to boot rather
than ignore a path you wrote.

> **Security.** Mapping `/dev/dri` (or reserving an NVIDIA device) gives the
> container direct access to the GPU and its driver — a real kernel attack
> surface, and one shared with anything else using that card. Do it on hosts you
> control. It is not appropriate on a shared or multi-tenant machine, and it is
> the reason these lines ship commented out rather than merely unused.

### What does not change

A hardware backend may change **how** a representation is produced and never
**what it is**. An H.264 rung encoded by `h264_vaapi` is still `avc1.*`, in the
same adaptation set, at the same bitrate, with the same segment layout — so the
manifests, the serving routes, the progressive downloads and the stored rows are
identical to a software install's. That is what makes turning it back off
config-only.

Three things stay on the CPU whatever the setting says:

* **AV1**, always. Hardware AV1 *encode* exists on Arc, Ada and RDNA3 and nowhere
  else, and on other devices it either is not built or produces something these
  bitrate budgets were never tuned for. `TRANSCODING_AV1_ENABLED` means "spend
  CPU for ~45% fewer bytes"; silently turning that into something else would be a
  different setting wearing the same name.
* **Trick-play**, the dense one-frame-per-second scrubbing rendition. It is its
  own pass, a hardware encoder buys nothing on it, and its rate control is not
  tuned for that shape.
* **The standalone web-video ladder** (`libx264`). On CMAF the `/download` videos
  are *derived* from the ladder rather than re-encoded, so they inherit whatever
  encoded the rungs — and are still H.264 either way.

### When it goes wrong

**At boot.** The api probes `ffmpeg -encoders` and refuses to start if the chosen
backend's encoder is absent, naming the combination. `TRANSCODING_HEVC_ENABLED`
with a backend that has no HEVC encoder in this build is called out specifically,
because the fix is usually `TRANSCODING_HW=off` — which keeps HEVC, on
`libx265` — and not `TRANSCODING_HEVC_ENABLED=false`.

**At job time.** The boot probe proves the *encoder* is in the build. It cannot
prove the *device* is reachable, and that is the failure a real deployment hits:
the image has `h264_vaapi`, so the api boots and looks healthy, and nobody mapped
`/dev/dri` in, so every upload dies. The job error names the backend, the device
path and this setting. A **missing device node is permanent** — the retry finds
the same empty `/dev`, so it dead-letters immediately instead of costing a quarter
of an hour of backoff to say what it already knew. Everything else (a busy GPU, a
wedged driver, an encoder session limit) stays retryable, because those recover.

**There is no automatic per-job fallback to the CPU, on purpose.** A deployment
that quietly fell back would have no way to tell "my GPU is working" from "my GPU
has been broken for a month and every video costs several times what I budgeted";
the failure mode is a performance cliff nobody sees until the queue backs up. The
job fails, the error says which knob to turn, and you decide.

**Turning it off is config-only.** `TRANSCODING_HW=off` and a restart. Already-
encoded trees are ordinary H.264 and keep serving; nothing is re-encoded and there
is no back-catalogue job in either direction.

## Direct delivery — presigned redirects instead of proxying every byte

By default every media byte a viewer receives is read out of the store by the Go
API and streamed through it. That is the **authoritative** path, it re-checks
authorization on every request, and it never goes away. Direct delivery is an
optional shortcut: for requests that are already servable to an anonymous
visitor, the API answers `307` with a short-lived signed object-store URL and the
viewer fetches the bytes from the store instead.

**Turning it on.** One admin setting — `delivery_presign_enabled`, on the
Advanced page under *Delivery*. Default **off**. Flipping it takes effect on the
next request; there is no restart and no env variable. It is inert unless the
store can sign URLs, so on a local-filesystem install it does nothing.

**Two prerequisites the API cannot check for you, and both fail SILENTLY.** The
server's view of a presigned request is identical whether or not the viewer can
actually use it: it mints a valid signature, answers `307`, and logs nothing. The
failure is entirely in the browser.

1. **`STORAGE_S3_ENDPOINT` must be reachable from the VIEWER'S browser, not just
   from the API.** The presigned URL is minted from that one value — there is no
   separate public-endpoint setting — so it is simultaneously the address the API
   dials and the address a viewer is redirected to. If the API reaches the bucket
   over a private name, every viewer is redirected somewhere that does not
   resolve. Reproduced 2026-09-03 against the shipped `storage` compose profile:
   with `STORAGE_S3_ENDPOINT=minio:9000` (the value this repo's own compose header
   documents) the API correctly answered

   ```
   HTTP/1.1 307 Temporary Redirect
   Location: http://minio:9000/vidra-media/streaming-playlists/<id>/cmaf/chunk-0-00001.m4s?X-Amz-Algorithm=AWS4-HMAC-SHA256&…
   ```

   …and `minio` does not resolve outside the compose network, so playback breaks
   platform-wide while every server-side signal stays green. This bites the
   real self-hosting shape where MinIO runs on the same host as Vidra and is
   dialled internally: the bucket needs a name that resolves for both, and
   `STORAGE_S3_ENDPOINT` must be that name.
2. **The bucket's CORS policy must allow the instance's public origin.** hls.js
   fetches segments with XHR, so a redirect to a bucket that does not return
   `Access-Control-Allow-Origin` for your origin is a cross-origin failure in the
   browser and, again, a clean `307` on the server. A bucket scoped to one
   origin is the usual cause when a second environment (a beta or staging
   hostname sharing the production bucket) cannot play anything.

Verify both before enabling for real, from a machine that is not the server — the
`curl` recipe under *Verifying it* checks the redirect, not whether a viewer can
follow it. Turning the setting back off restores API-streamed delivery on the very
next request, so the rollback is instant.

**It is deliberately unavailable in two situations**, both decided at boot:

- `STORAGE_BACKEND=local` — the filesystem has no HTTP surface to redirect to.
- a storage migration is configured (`STORAGE_MIGRATION_TARGET_*`) — during
  dual-read an object may be in either store, and a URL signed against the wrong
  one is a 404 the API can no longer rescue. Finish and unconfigure the
  migration, then enable delivery.

The boot log says which applies (`direct object delivery available` /
`… disabled while a storage migration target is configured`).

**What never gets a signed URL**, whatever the setting says:

| Never redirected | Why |
|---|---|
| Anything not `public` + `published` | Private, unlisted-by-password, draft, scheduled, quarantined and blocked media stay behind per-request authorization. A signed URL is transferable; an authorization decision is not |
| Password-protected media, even with a valid `?pt=` token | The token is scoped to one viewer's unlock; a signed URL would outlive and outrank it |
| Any request carrying `?pt=` or an `Authorization` header | Trading one credential for a longer-lived one, and keeping `?pt=` out of intermediary logs |
| Official downloads a logged-out visitor could not take: `downloads_enabled` or `downloads_anonymous_enabled` off, or the video's own download flag off | A signed-in user or moderator who may still download gets the **bytes**; they do not get a shareable URL. With `downloads_enabled` off nobody downloads at all |
| HLS playlists (`.m3u8`) | This origin rewrites their relative URIs (playback token, generation version). A copy served from the store points players at URIs that do not resolve |
| `storyboard.vtt` | Its cues reference `storyboard.jpg` relatively; it only works served next to that route |
| The IPFS gateway's own redirect | Unchanged — a pinned public asset still prefers the immutable CID |

`downloads_users_enabled` off on its own is a soft limit: while
`downloads_anonymous_enabled` is on, a member can sign out and download any
public video as a visitor. It is binding only for videos a visitor cannot see
(private, internal, sensitive-gated). To stop account holders from
downloading public videos, turn the logged-out switch off as well.

Everything else — originals, the VP9 alternate, downloads, extracted audio, HLS
**segments** (canonical and imported-PeerTube shapes), thumbnails, storyboard
sprites, avatars, banners, public playlist covers — is eligible.

**Signature lifetime is one hour** and is not configurable. The redirect itself
is cached for five minutes (`private, max-age=300, must-revalidate`), well inside
that, so a browser never replays an expired signature. The signed URL also pins
the response's `Content-Type`, `Content-Disposition` and a *private* cache policy,
so a redirected download still saves under the creator's filename and a redirected
video still plays inline — those headers are inside the signature and cannot be
edited by the viewer.

**Verifying it.** With the setting on and an S3-backed install. Note these are
**GET requests with the body discarded** (`-o /dev/null -D -`), not `curl -I`:
the media routes are GET-only, so a HEAD answers `405` and tells you nothing
about delivery.

```bash
# A public video's original should answer 307 with a signed Location.
curl -s -o /dev/null -D - https://example.org/api/v1/videos/<id>/original
#   HTTP/2 307
#   location: https://<bucket>.<endpoint>/web-videos/<id>.mp4?X-Amz-Signature=…
#   cache-control: private, max-age=300, must-revalidate

# The same request with a credential must NOT redirect.
curl -s -o /dev/null -D - -H "Authorization: Bearer <token>" \
  https://example.org/api/v1/videos/<id>/original
#   HTTP/2 200
#   cache-control: private, no-store

# A private video's original must NOT redirect, for anyone.
curl -s -o /dev/null -D - -H "Authorization: Bearer <owner-token>" \
  https://example.org/api/v1/videos/<private-id>/original
#   HTTP/2 200

# Follow the signed URL: same bytes, same headers the API would have sent. -L
# really does fetch the whole object, and prints BOTH header blocks — the API's
# 307 and then the store's 200.
curl -s -o /dev/null -D - -L https://example.org/api/v1/videos/<id>/download/original \
  | grep -i 'HTTP/\|content-disposition\|content-type'
```

**Rolling back** is the setting, not a migration: turn `delivery_presign_enabled`
off and the next request is served by the API again. Already-issued signatures
stay valid until they expire (up to an hour) — if you are turning it off because
media leaked, also make the object non-public (delete it, or change its privacy;
the API refuses to sign it again immediately) and rotate the store credentials if
the leak was of the signing key itself.

**Cache headers.** Every media response a VIEWER can receive is `private`,
because a shared cache entry can outlive the authorization decision that
produced it and Vidra cannot invalidate a cache it does not know about. The one
exception is the CDN edge's own origin fetch — a request the API can recognise,
because the marker is one it minted itself — which is answered `public` with the
same max-age. That promotion was gated on purge being *exercised* rather than
merely built; it is, at every call site listed under **What fires a purge**
below, with a persisted retry behind each one. Current policy (the viewer's
side; the edge's is the same window with `public` swapped in): whole-file media
(originals, downloads, webm, audio)
`private, max-age=3600, must-revalidate`; per-video assets (thumbnails,
storyboards, captions) and identity images `private, max-age=300,
must-revalidate`; HLS `private, max-age=31536000, immutable` on a
generation-versioned URL and `private, max-age=0, must-revalidate` otherwise; and
`private, no-store` for anything requested with a playback token or an
Authorization header. Captions are the one eligible-looking asset that is never
redirected today — they are read as a stream that does not expose a storage key —
so they take the cache policy only.

## CDN delivery — an edge in front of this API

The same machinery as direct delivery above, with a different destination: for a
request that is already servable to an anonymous visitor, the API answers `307`
with a **CDN edge URL** instead of proxying the bytes or signing an object-store
URL. Vidra contains no CDN-vendor code and names no provider; a CDN is described
entirely by configuration.

**Point the CDN at this API, not at your object store.** This is the one thing
that has to be right and that nothing here can check for you. The edge URL is
`DELIVERY_CDN_BASE_URL` plus the API's own media route path, query and all:

```text
DELIVERY_CDN_BASE_URL=https://cdn.example.com
  → https://cdn.example.com/api/v1/videos/<id>/hls/cmaf/chunk-0-00001.m4s?v=<tag>&__vidra_edge=1
  → https://cdn.example.com/api/v1/videos/<id>/original?__vidra_edge=1
```

So the CDN's **origin** is the api host, serving the same routes a viewer would
reach directly. Three expectations of the edge, none of them unusual:

* **Forward `Range`.** Seeking in a progressive original is a Range request; an
  edge that swallows it turns every seek into a whole-file fetch.
* **Honour the origin's `Cache-Control`.** The api decides what is cacheable and
  for how long, per class — see the table below. An edge with a fixed TTL of its
  own overrides that and there is nothing Vidra can do about it.
* **Pass the query string through, as part of the cache key.** `?v=<tag>` is the
  transcode generation and `?audio=false` selects a different file. An edge that
  strips or ignores the query will serve one generation's bytes under another's
  URL, which is the exact failure this topology exists to make impossible.
* **Do not key on `Origin`** — forwarding it is harmless, keying on it only
  fragments the cache. Media answers the edge with a constant
  `Access-Control-Allow-Origin: *`, no `Access-Control-Allow-Credentials` and no
  `Vary: Origin`, whatever `Origin` the fetch carries, so one entry is correct
  for every viewer behind the edge. See *Cross-origin reads* below for why the
  api makes that guarantee itself rather than trusting a cache key.

**This changed in the A33 remediation, and an existing deployment must
repoint.** `DELIVERY_CDN_BASE_URL` used to be a base over your *bucket*, with
the edge URL being the base plus the storage object key. The runtime
`delivery_cdn_enabled` toggle defaults off, so upgrading alone changes nothing —
but if you had it on, repoint the origin at the api before turning it back on,
or every edge URL will 404 against a bucket that has no such key.

**Why the API and not the bucket.** A key-addressed origin has to be readable by
the CDN, and the obvious way to grant that — a public-read bucket policy —
makes **every object in the store world-readable**, a private video's original
and poster included, because public and private media share `web-videos/`,
`thumbnails/` and `streaming-playlists/` and no key prefix separates them.
Purging the edge after a privacy flip then sends the very next request back to
an origin that still serves the object, so it is simply re-cached. That was
measured on a lab bucket during the A32/A33 acceptance run: a correct 18-key
purge undone by one request. With the api as origin:

* your media bucket needs **no public policy at all**, and every cache miss and
  every revalidation re-runs the route's own authorization — a video flipped
  private is refused to the edge on its next fetch, exactly as to a viewer;
* the edge caches the **API's** response headers, so a redirected official
  download keeps the creator's filename (`Content-Disposition`) and media
  answers with a real `Content-Type` instead of `application/octet-stream`;
* the `?v=` generation tag reaches the edge, so a re-transcode is a **new URL**
  rather than the same key with different bytes behind it.

**How the API recognises your edge.** Every edge URL Vidra mints carries a
`__vidra_edge=1` marker, which the CDN forwards to the origin as part of the
request it was asked for. That is how the api answers the edge's own fetch with
bytes rather than a redirect back to the edge — a loop. It needs nothing
configured on your side beyond forwarding the query string, and it is **not a
credential**: anyone may send it, and all it can do is decline the redirect and
take the authoritative path, which is authorised exactly as every media request
already is.

**What the edge is allowed to store.** Media responses are `private` for every
caller except the edge's own origin fetch of a publicly servable object, which
gets the same window promoted to `public`:

| what | to a viewer / any intermediary | to the edge (public object) |
|---|---|---|
| `?v=`-stamped HLS child | `private, max-age=31536000, immutable` | `public, max-age=31536000, immutable` |
| unversioned HLS child | `private, max-age=0, must-revalidate` | `public, max-age=0, must-revalidate` |
| `/original`, `/webm`, `/download/*` | `private, max-age=3600, must-revalidate` | `public, max-age=3600, must-revalidate` |
| thumbnail, storyboard, avatar, banner, playlist cover | `private, max-age=300, must-revalidate` | `public, max-age=300, must-revalidate` |
| HLS playlists, `storyboard.vtt` | `private` (never redirected) | never reaches the edge |
| anything with `?pt=` or `Authorization` | `private, no-store` | never reaches the edge |

Only the edge's URL carries the marker, so the shared entry and the private one
are different URLs, and no viewer's request can be answered from the shared
entry. Playlists stay on the origin for a reason the bucket topology never had:
they are the generation switch, the one URL whose bytes must change the instant
a new transcode generation is promoted.

**Cross-origin reads: what the edge stores is a constant.** A federated
follower renders its own player against this instance's HLS, so public media
carries a CORS header. On the edge's origin fetch that header is always exactly
`Access-Control-Allow-Origin: *`, with no `Access-Control-Allow-Credentials` and
**no `Vary: Origin`** — the same three headers whatever `Origin` the fetch
carried, and whatever your `CORS_ALLOWED_ORIGINS` says.

That is deliberate, and it is the api taking an obligation off your CDN rather
than putting one on it. A viewer's own request is unchanged: an allow-listed
browser origin still gets the credentialed echo plus `Vary: Origin`, because
that answer is per-viewer and is never cached anywhere shared. The edge's is
not per-viewer — it is **one entry served to everybody behind that edge** — so
if the api answered it with an allow-listed origin's credentialed echo, a CDN
that forwards `Origin` upstream without including it in its cache key would
hand that one origin's answer to every other origin's player, and federated
playback would break for everyone but the instance's own frontend. Measured on
2026-09-08 against a caching edge; closed in the api rather than in a sentence
telling you to configure your cache key correctly.

You therefore need no `Origin` handling for media at all. Forward it or do not;
key on it or do not; the answer is the same either way.

**Turning it on is two steps, deliberately.** `DELIVERY_CDN_BASE_URL` (env,
needs a restart) makes the CDN *exist*; the `delivery_cdn_enabled` admin setting
on the Advanced page under *Delivery*, default **off**, makes it be *used*.
Setting the base URL alone changes nothing. That split is what lets you wire and
restart on a calm afternoon and then flip delivery on — and back off, in seconds,
with no restart — during an incident. The boot log confirms what was accepted
(`cdn delivery available`).

**Ordering.** When more than one optional source can serve an object, the order
is IPFS gateway → CDN → presigned → API proxy. The CDN beats a presigned URL
because a signed URL is a per-viewer bearer credential that expires, is
uncacheable at every layer, and meters object-store egress per viewer. The IPFS
mirror keeps its place ahead of both — it shipped first and has its own master
switch, so if you want the edge to take thumbnails, turn the mirror off.

**What never goes to the edge** is exactly the direct-delivery table above:
non-public or unpublished media, anything carrying `?pt=` or an `Authorization`
header, HLS playlists, and `storyboard.vtt`. A CDN can therefore front only
public, published, uncredentialed media. **CDN-fronted private playback is not
this feature** — it needs signed-URLs-at-the-edge, which is a different
mechanism and a later decision.

**Your bucket stays private, and should.** Nothing about a CDN requires the
object store to be reachable by anyone but this api. If you previously opened it
so a key-addressed edge could read it, close it again — that policy is a
decision to publish every video on the instance, and it is no longer buying you
anything.

**Purge.** Purge names **URLs**, because that is what the edge holds entries
under. A video's invalidation is therefore a fan-out over the media routes that
video occupies (its poster, its original at both `/original` and
`/download/original`, each rendition download with and without `?audio=false`,
and every `?v=`-stamped segment), not over its object keys.

```bash
DELIVERY_CDN_PURGE_URL={url}            # Varnish / nginx purge module
DELIVERY_CDN_PURGE_METHOD=PURGE         # the default; may be omitted

DELIVERY_CDN_PURGE_URL=https://api.example.com/purge?url={url_encoded}
DELIVERY_CDN_PURGE_METHOD=POST
DELIVERY_CDN_PURGE_TOKEN='Bearer <token>'   # default header: Authorization
```

Placeholders are `{url}` (the edge URL), `{url_encoded}` (the same, encoded for
a query value) and `{key}` (the edge URL's path and query with no leading
slash). `DELIVERY_CDN_PURGE_TOKEN` is
a **secret**: sent header-only, never logged, and never echoed in an error — the
request URL is stripped out of transport errors too, because some purge APIs want
the credential in the query string.

Leaving `DELIVERY_CDN_PURGE_URL` empty is legal and means the edge cannot be
invalidated from here: a deletion, a privacy flip or a takedown will not reach
it. The API warns about that once at boot rather than at the moment you need it.

**What fires a purge.** A video's deletion (directly, through its channel, or
through an admin block), a privacy flip away from public, a per-video download
flip that closes, the replacement of a video's poster or storyboard sprite, the
replacement or deletion of an avatar, banner or public playlist cover, an
account deletion, and the instance-wide `downloads_enabled` toggle closing. Each
is best-effort: a purge failure is a logged warning with a
`purged`/`failed`/`url_set_complete` count and never a failed request.

**What a purge does not reach.** The byte-slice URLs of an imported
single-file rendition (`?br=<offset>_<length>`) are not purged: one video's run
to thousands and a purge is one call per URL. The edge is instead told to hold
a slice for five minutes and revalidate. Once the video is private, deleted or
unpublished the revalidation is refused; once it is unlisted the revalidation
is answered but marked `private`, so the edge stops storing it. Either way a
slice can outlive the change at the edge by up to five minutes, for a viewer
who already holds its URL. That bound is the origin's `max-age`: an edge
configured to override origin cache headers (a minimum TTL, "cache
everything" with its own lifetime) makes it whatever that setting says.
Slice URLs are signed (`&bs=`), so the only ranges served are the ones a
playlist of the current generation declared, and only while
`HLS_VIRTUAL_SEGMENTS` is on. Rotating the server secret (`JWT_SECRET`)
invalidates the slice URLs in playlists a player already holds: those segments
answer 404 until the player refetches the playlist.

The last two are **queued jobs** rather than detached fan-outs, because both are
too big to lose to a restart: an account deletion carries a snapshot of every
URL of every video it is about to cascade away, and closing downloads globally
starts a **leased, resumable walk** over the whole public catalogue that resumes
from a persisted cursor after a restart. Both appear on the admin jobs page as
the `cdn_purge_jobs` queue.

**A refused purge is retried.** An edge that answers 500 is an outage, not a
verdict. Every URL a purge attempt could not invalidate is persisted and retried
on an exponential backoff — **1, 2, 4, 8, 16, 32 and 60 minutes** after the
immediate pass, so roughly **two hours** of trying — and then dead-lettered with
its URL list kept. What you see:

* `GET /api/v1/admin/system` → `cdn_purge` carries `pending_retries`,
  `oldest_pending_seconds` and `dead_letters` alongside this process's counters.
  The first three survive a restart; the counters do not.
* the admin jobs page → the `cdn_purge_jobs` queue's depth and its dead letters.
* `vidra doctor` → a **cdn purge backlog** line: ⚠ when anything has
  dead-lettered (nothing will try again — invalidate it by hand at the provider
  and check `DELIVERY_CDN_PURGE_URL`/`_METHOD`/`_TOKEN`), ⚠ when the backlog is
  older than three hours, ✓ otherwise.

Until a purge lands, the edge keeps serving the object. There is no upper bound
on that once a job has dead-lettered: Vidra sets no TTL at the edge, so the
provider's own default is the only other limit.

**What still cannot be named.** Two URL sets exist that no purge can address,
and both are reported through `url_set_complete` rather than passed over. A
**superseded transcode generation's** children were served under a `?v=` tag
that is the promoted playlist's own `updated_at`, which nothing records once the
row moves on — they stop existing when media GC collects the generation. And a
**channel handle rename** strands `/api/v1/channels/<old>/avatar` and
`/banner` at the edge under a name the new row cannot reconstruct; if you rename
a channel on a CDN-fronted instance, invalidate those two URLs by hand.

**Verifying it.** As with direct delivery these are GET requests with the body
discarded — the media routes are GET-only and a `curl -I` answers `405`.

```bash
# A public video's original should answer 307 to the edge.
curl -s -o /dev/null -D - https://example.org/api/v1/videos/<id>/original
#   HTTP/2 307
#   location: https://cdn.example.com/api/v1/videos/<id>/original?__vidra_edge=1
#   cache-control: private, max-age=300, must-revalidate

# Follow it: the edge must serve the same bytes. A 404 here means the CDN's
# origin is not this api — see the top of this section.
curl -s -o /dev/null -D - -L https://example.org/api/v1/videos/<id>/original
#   (from the edge) cache-control: public, max-age=3600, must-revalidate

# The origin's own answer to an edge-shaped request, without the edge in the
# way: bytes, never a redirect, with the shared policy the edge is governed by.
curl -s -o /dev/null -D - "https://example.org/api/v1/videos/<id>/original?__vidra_edge=1"
#   HTTP/2 200
#   cache-control: public, max-age=3600, must-revalidate

# A credentialed request must NOT redirect.
curl -s -o /dev/null -D - -H "Authorization: Bearer <token>" \
  https://example.org/api/v1/videos/<id>/original
#   HTTP/2 200
#   cache-control: private, no-store
```

**Rolling back** is the setting, not a migration: turn `delivery_cdn_enabled`
off and the next request is served by the API again. Turning delivery off does
**not** evict what the edge already holds — if you are turning it off because
something leaked, purge the object (or make it non-public, which both stops
Vidra handing out its edge URL and makes the origin refuse the edge's next
fetch) as well.

## Playback quality (QoE) — measuring whether delivery is actually better

Enabling a CDN raises an obvious question the section above cannot answer: is it
faster for *your* viewers? `GET /api/v1/admin/qoe/playback-health` answers it.
With no parameters it reports time-to-first-frame and rebuffer percentiles per
delivery source for the last 24 hours, so `cdn` and `api-proxy` sit next to each
other in the same table.

Verified IPFS playback, served same-origin under `/ipfs/`, reports as its own
source, `ipfs-verified`, rather than as `api-proxy` — so its first-frame time can
be compared with the proxy's before it is made the default. The API-proxied
reference route (`/api/v1/videos/…/ipfs-reference/…`) stays `api-proxy`. If
`IPFS_GATEWAY_URL` shares `PUBLIC_BASE_URL`'s origin, same-origin `/ipfs/` is the
trusted (unverified) gateway and is counted as `ipfs-gateway` instead; the api
logs one warning at boot, because on that configuration verified playback cannot
be measured separately.

Nothing is sent anywhere. There is no analytics provider, no external service and
no egress; the measurements are stored in this instance's own database and aged
out on a fixed schedule.

**The switch** is the `qoe_collection_enabled` instance setting (Advanced →
delivery, beside the two delivery toggles). Unlike those two it defaults **on**,
because it costs nothing and an instance that measures nothing cannot answer the
question above. Turning it off stops collection on the very next beacon — no
restart — and leaves what is already stored alone.

**What is stored about a viewer.** No IP address and no account id. Each event
carries a keyed digest derived from the instance's `JWT_SECRET`, scoped to a
single UTC day: within one day two events from the same viewer are recognisable
as the same viewer (which is how you tell one bad connection from a thousand),
and across days nothing links. Rotating `JWT_SECRET` re-derives the key, so
digests written before and after a rotation never correlate — that is intended,
and it changes no count, percentile or rollup.

**Retention** is fixed and enforced by a leader-elected worker, so exactly one
instance prunes no matter how many are running:

| Table         | Kept     | What it is                                    |
| ------------- | -------- | --------------------------------------------- |
| `qoe_events`  | 7 days   | Individual measurements — the incident detail. |
| `qoe_rollups` | 90 days  | Hourly counts and percentiles — what the admin view reads. |

A second leader-elected worker turns closed hours into rollups every 10 minutes.
If both api and worker roles are running (see *Splitting the api and the
workers*), the workers run in the **worker** role only.

**Two numbers that mean less than they look.** `verified_session_count` is how
many events carried a playback session id the server could check against a
signed token — which today happens only for password-protected videos, so on a
normal public catalogue it is 0 and the session ids are client-asserted. And
`rendition_reporting_supported` is `false` for the `native-hls` engine (Safari,
iOS) permanently: the browser picks the variant itself and exposes no hook, so
zero bitrate switches there is a capability gap, not flawless adaptive streaming.

## Account fingerprints

So staff can recognise someone returning after a ban, core remembers which
device, address and network each account's sessions came from
(`account_fingerprints`). Nothing acts on it automatically.

**What is stored.** Three keyed digests, never an address, cookie or User-Agent:
the device (the `vidra_device` cookie with the browser and OS), the address (for
IPv6, its /64) and the network (IPv4 /24, IPv6 /48). They are written when a
session is created or refreshed. The key derives from `JWT_SECRET`, so rotating
it makes everything stored before unmatchable.

**Retention.** An hourly leader-elected worker deletes a row 90 days after it was
last seen, except while the account is suspended or was closed by staff. Deleting an account
deletes its rows. An account staff closed before fingerprints existed is filled in
from the devices and sign-in networks already remembered about it.

**Looking an account up.** `GET /api/v1/admin/users/{id}/investigation` lists the
accounts seen on the same device, address or network, never the codes or an
address. An address or network more than 50 accounts share is ignored. Each lookup is written
to the audit log (`admin.user.investigate`), and refused if that fails. Staff can
confirm or dismiss a pair (`account_link_reviews`); the decision changes neither
account, has no expiry, and goes when either account is deleted.

**Automatic restrictions, report only.** `GET /api/v1/admin/restriction-preview`
lists the accounts that look like a banned or suspended person coming back, and
which restrictions each would get if they were automatic. Nothing applies them: it
is worked out on request, stores nothing, and is audited like a lookup
(`admin.restrictions.preview`). Dismissing a pair takes it off the list. The rules
are in the header of `internal/store/queries/restriction_preview.sql`; the limits in
`internal/admin/restriction_preview.go`. Reports count from the account's
record below, so deleting what was reported does not hide them.

The same page lists severe spammers, whom a moderator would be asked to suspend:
staff accepted reports marked "Spam or misleading" from 3 different people, all
filed in the last 30 days. Reports from before an earlier suspension or ban ended
do not count again. Only the chosen reason counts, not the reporter's words,
and accepting a report with several reasons accepts them all. A person can report the
same account again once staff resolved their last report of it, accepted or not. So resolve the open
reports about an account when you suspend it, and any filed while it lasts: until then,
those people reporting it again files nothing. Any one video, comment or message they can report only once.

**What an account was reported for.** Deleting a video or comment deletes its
reports, so a database trigger also notes each report against the account it was
about (`account_report_records`): who reported, the kind of content, the chosen
reasons, the dates and the outcome, never the reporter's words or the content. The
investigation above lists the ones staff accepted. A report that was not accepted is
dropped 90 days after it was filed once the report itself is gone. An accepted one
is kept until the account is deleted or an admin removes it, and who reported is
forgotten after 90 days. Staff who delete content before accepting the report leave
it unaccepted. Reports lost before this existed cannot be recovered.

**Behind a proxy or CDN**, set `TRUSTED_PROXY_CIDRS`. Without it core may see the
proxy's own public address for every visitor, and unrelated accounts would share
one. Private addresses are never recorded.

## IPFS mirror (pinset) — a distribution surface, not a backup

To keep full pins off the application disk, point `IPFS_API_URL` at a dedicated remote Kubo RPC endpoint. The worker streams objects from the configured storage backend (including S3) into the node. The node stores the pin. Set `IPFS_GATEWAY_URL` to the visitor-facing gateway. Configure Kubo's [API authorizations](https://github.com/ipfs/kubo/blob/v0.43.1/docs/config.md#apiauthorizations) and put its bearer token in `IPFS_RPC_TOKEN` on the application and worker. Supply a different credential in `IPFS_PRIVATE_RPC_TOKEN` for a dedicated private swarm. Authenticated RPC requires HTTPS and rejects redirects. Keep RPC access limited to your workers and API hosts. Gateway requests from browsers never carry the RPC credential.

When `IPFS_ENABLED=true` (`IPFS_API_URL` + `IPFS_GATEWAY_URL` required), the mirror
add+pins **only already-public media** — public+published videos and their
derivatives (HLS tree, thumbnail, storyboard, captions, VP9), non-unlisted
user/channel avatars+banners, and public playlist covers — to a Kubo node, records
each CID in the `media_ipfs_pins` ledger, and exposes the CID / gateway URL
additively in API responses. Nothing private/unlisted/quarantined/DM/export is ever
pinned (the eligibility gate is a hard privacy fence). Local/S3 stays the only
authoritative copy.

For bandwidth offload, the existing stable asset endpoints return a short-cache
`307 Temporary Redirect` to `{IPFS_GATEWAY_URL}/ipfs/{cid}` when the ledger row has
the expected media class, is `pinned` on the **public** network, and contains a valid
CID. This applies to public video thumbnails, storyboard JPEG sprite sheets,
user/channel avatars and banners, and public playlist covers. The storyboard VTT
remains on the application endpoint so its relative `storyboard.jpg` cue stays
correct. If a pin is absent, pending, failed, private-network, invalid, or the lookup
fails, the same request transparently serves the authoritative local/S3 object.
Private-swarm CIDs are never used in a redirect or exposed to clients.

### Managed public cache

Administrators can explicitly adopt the managed policy through
`GET/PATCH /admin/ipfs/config`. Save the complete configuration with its current
revision; a stale revision returns `409` without partially changing settings.
`internal` means the host integration owns the configured public Kubo service;
`external` means the operator owns it. These values do not move existing pins
or accept arbitrary RPC endpoints. Existing external behavior continues until
the first policy save. In this release, adopted external policy pauses new copies
with `capacity_unknown` because trusted host capacity is unavailable.

Internal operation requires the meta-repository's fixed-service manager socket
at `IPFS_MANAGER_SOCKET`. The API never receives the Docker socket. Desired
configuration and observed/applied state are reported separately; saving settings
does not prove that Docker started successfully. Apply/restart requests carry an
idempotency UUID and expected revision. Preserve the host manager's durable
operation ledger when restoring: an older database must not overwrite a newer
host operation sequence.

Publication pause stops new admissions, while valid existing delivery, privacy
withdrawals, and interrupted-copy recovery continue. The independent
`delivery_ipfs_enabled` setting controls viewer delivery. With `IPFS_ENABLED=false`,
delivery requires an explicit true setting even when a public node is configured.
Use the authorized, non-caching public gateway route from the meta deployment;
raw Kubo gateways can serve withdrawn cached blocks. Global peers may retain
copies of anything previously published.

The cache prioritizes new public media, then coalesced authorized playback demand,
then optional old-media backfill. Backfill stays off by default. A ready HLS tree
is preferred over redundant originals/WebM.
An original admitted before its HLS tree becomes ready may finish; existing
copies are not preempted solely to change representations.
Inventory records exact object sizes before copying; admission reserves
conservative overhead, enforces the configured
worker/rate limits, and requires fresh measured node usage and disk headroom.
An oversized object or a copy requiring more than 24 hours stays deferred.
Lowering the budget retires cold managed pins gradually; recently watched,
shared, legacy, and unrelated manual pins remain protected. The budget can remain
exceeded when only protected pins remain, so inspect the reported pause reason.

The source rate limits bytes copied into Kubo, not viewer bandwidth or an ETA.
Concurrent copies share the configured rate. Unknown/stale capacity blocks new
admissions. An expired copy retains its reservation until a confirmed later node
restart proves its request stopped. Known returned roots are recorded durably
and retired under exclusive cleanup before new admissions resume. Failed cleanup
keeps this fence until recovery; `recovering_copy_cleanup` reports that state.
An Add transport failure may hide a successfully pinned root whose CID never
reached the application. Such unaccounted pins remain measured in actual usage
and visible to pinset verification; they are not swept automatically because an
unknown pin may belong to an operator. Investigate them before manual removal.

Playback sessions expose the current authorized IPFS HLS URL only for a complete,
eligible generation, alongside the exact authoritative HLS URL. Clients can fall
back from IPFS to authoritative/CDN HLS and then the original without triggering
re-encoding. Later pin completion does not require interrupting working playback.

### Local-only vs live public mode

The compose `ipfs` service is local-only unless the operator explicitly sets
`IPFS_PUBLIC_NETWORK=true`. Its init hook blocks all swarm addresses, removes
bootstrap peers, and disables routing, providing, and relay/NAT traversal in local mode. Live mode restores the
public bootstrap/DHT provider configuration and enables relay reservations plus
hole punching so a NAT'd node can actually serve an independently operated public
gateway. Merely having outbound swarm peers is not proof of public retrievability.

From the meta-repository, `make ipfs-live` starts both tiers with the intended
split: `IPFS_ENABLED=true`, public networking on, the client gateway defaulting to
`https://ipfs.io`, and `IPFS_MIRROR_PRIVATE=true` pointed at the separate keyed
node. To exercise the backend node directly:

```bash
IPFS_ENABLED=true \
IPFS_PUBLIC_NETWORK=true \
IPFS_GATEWAY_URL=https://ipfs.io \
docker compose --profile core --profile ipfs up -d --build
```

The Kubo RPC (`:5001`), private RPC (`:5002`), local gateway (`:9090`), and private
Cluster REST (`:9094`) bind to host loopback in the reference compose file; never
publish an RPC port to an untrusted network. Only the public libp2p swarm port
(`:4001` TCP+UDP) is host-public. The live integration workflow adds a fresh real
MP4, retrieves its unique CID through an independent public gateway, and compares
the bytes. `make test-ipfs-integration` keeps this proof opt-in locally via
`IPFS_TEST_PUBLIC_GATEWAY_URL` + `IPFS_TEST_VIDEO_PATH`.

**The pinset is a distribution surface, never a backup.** Do **not** back up the
Kubo datastore for durability — it holds only re-derivable copies of already-public
bytes:

- **Backup source of truth stays PostgreSQL + the authoritative blob store.** The
  DB dump + media snapshot (above) is a complete, restorable backup on their own.
- **The pinset is re-derivable.** After a node loss, a fresh node, or a restore,
  run `POST /api/v1/admin/ipfs/reconcile` (admin, audited). It re-arms any
  dead-lettered pins and seeds a pin intent for every eligible public object that
  has no ledger row; the mirror worker then re-adds+pins them from the authoritative
  store. It is idempotent — a second run enqueues zero. Watch progress and node
  health with `GET /api/v1/ipfs/status` (counts per state/class + `node_reachable`).
- **Node GC — and unpinning is not forgetting, even on your OWN gateway.**
  Unpinning (on delete, on a moderator block, or when a video goes private / a user
  goes unlisted) only marks a CID's blocks collectable. **The blocks stay in the
  datastore and this instance's own gateway keeps serving the CID, at the same URL,
  until a garbage collection runs.** Measured, not assumed: after a block unpinned
  every class of a video, all four of its unique CIDs still answered `200` from the
  local gateway, and only a collection turned them into `404` (a still-pinned
  control CID stayed `200` through the same pass). So a takedown is not complete on
  your gateway until the collector has run. Two remedies, pick one:
  - `IPFS_GC_AFTER_UNPIN=true` — the mirror runs `repo gc` itself after any pin-queue
    batch that completed at least one unpin, and logs `ipfs_repo_gc` with the number
    of unpins and blocks removed. **Off by default**: the collector sweeps the whole
    datastore, so it costs minutes of I/O on a large repo for a handful of freed
    blocks. `blocks_removed: 0` is normal when another live pin still shares the CID.
  - run the node with GC enabled (`ipfs daemon --enable-gc`, or a `repo gc` cron) —
    cheaper per takedown, but removal happens on the node's schedule, not on the
    moderator's.

  A CID is unpinned only after a reference check confirms no other live pin shares
  it (content-address dedupe), so neither remedy can collect bytes another object
  still publishes.
- **Capacity visibility and the unmanaged ceiling.** With the metrics endpoint on,
  `vidra_ipfs_budget_bytes`, `vidra_ipfs_repo_used_bytes`,
  `vidra_ipfs_filesystem_free_bytes` and `vidra_ipfs_admission_paused{reason}` (1
  only while paused) track the mirror's disk; the worker logs `ipfs_admission_paused`
  / `ipfs_admission_resumed` once per transition, and `/admin/system`'s `ipfs`
  component carries the numbers and the reason in its detail. An **unmanaged** node
  (no adopted publication policy) used to have no ceiling at all — the pin queue
  filled the volume, which usually also holds Postgres and the media scratch. Set
  `IPFS_REPO_BUDGET_BYTES` (default `0` = none): at that `repo/stat` RepoSize the
  mirror stops *adding* (unpins always run) and resumes by itself when space frees.
  It is a repo-size budget, not a free-space floor — core cannot see the node's
  filesystem and RepoSize excludes flatfs slack — so set it **below disk size minus
  database growth minus media scratch**. It is probed once per drain tick (over it the drain claims removals only), so a
  tick's adds can overshoot it. Only the public node is
  budgeted.
- **What an HLS tree pins — playback files only.** The mirror wraps exactly the
  files the HLS routes serve (master, variant playlists, init and media segments,
  trick-play, the DASH manifest); it does **not** pin each rendition's progressive
  `video.mp4` / `video-only.mp4`, the `audio.m4a`, or `vp9.webm`. The downloads are
  never referenced by a playlist and are served from primary storage under the
  download policy, not through the mirror. **A video pinned before this change keeps
  its old, larger root until it is re-pinned** (a re-transcode does it, or the bulk
  re-pin below). Once a row has moved to the new root, the superseded root's
  blocks are freed only by a garbage collection — see "Node GC" above.
- **Bulk re-pin to the playback-only set, then GC, THEN measure.** Deploying Tier A
  alone barely lowers disk use: existing pins keep their old roots. Order matters:
  1. **Re-pin.** Admin -> IPFS -> "Re-pin existing videos to the playback-only set"
     (or `POST /api/v1/admin/ipfs/repin-playback-only`; progress at the same path
     with `GET`). The leader's mirror worker takes it from there, 8 rows per 30 s
     step, each through the ordinary pin path (admission, reservation, trailer check,
     repo ceiling). It re-adds the playback-only tree, records the new root, and
     unpins the old one only if no other row shares that CID. Blocks are
     content-addressed, so the new root re-uses the old files' blocks and grows the
     repo only by directory nodes. It **pauses** (status `paused`, with the reason)
     while the node is at its budget (`IPFS_REPO_BUDGET_BYTES` / the managed
     budget): raise the budget briefly rather than waiting on space this very job
     frees. A row is re-added only if its recorded root is not smaller than the
     served bytes plus half the non-served bytes in the store, so a second run (or a
     resume after a restart) finds nothing left to do. `blocked` counts rows the
     publication policy would not re-admit (for example `legacy` rows with
     backfill off) - enable backfill or leave them. A video is briefly `pending`
     while its tree is re-added; playback falls back to primary storage meanwhile.
     Cancel (Admin -> IPFS, or `DELETE` on the same path) stops arming new rows,
     including from `paused`; rows already armed finish. A re-add that exhausts its
     attempts returns the row to its old root (counted `failed`, `last_error` kept),
     never to a removal. A process crash between pinning the new root and unpinning
     the old one leaks the old root on the node (extra disk, nothing lost); it shows
     up as `unaccounted_node_pins` on `/admin/system` and is removed by unpinning it by hand.
  2. **GC.** Unpinning frees nothing until the node collects: run `ipfs repo gc` (or
     rely on `--enable-gc`, or `IPFS_GC_AFTER_UNPIN=true`) once the run reports
     `completed`.
  3. **Measure** (Tier A's by-construction ~5x is a computation, not a measurement):
     - record `repo/stat` RepoSize and NumObjects and the pin count by class
       (`GET /api/v1/ipfs/status`) in `docs/` - once before step 1 and once after 2;
     - for one real ladder, the tree size before and after (`ipfs files stat
       /ipfs/<root>` on the old and new root, or `byte_size` before/after) and that
       no download asset (`video.mp4`, `video-only.mp4`, `audio.m4a`, `vp9.webm`) is
       reachable through the gateway after the re-pin **and** the GC;
     - measure the copy reservation factor on a real HLS tree (F1 used a synthetic
       3-rendition ffmpeg tree and a 64 MiB sample) and re-set it with stated
       headroom if it differs;
     - only then compute the real multiple and decide whether Tier B is worth it.
     `bytes_saved_estimate` in the status is the ledger's own figure; the disk figure
     is the RepoSize delta after the GC.
- **Probe cadence.** `IPFS_HEALTH_PROBE_INTERVAL` (default `5m`, minimum `10s`) is
  how often **every** role re-asks the gateway whether it is serving and re-compares
  the pin ledger against the node's pinset. It is the bound on how long the api
  keeps redirecting viewers to a gateway that stopped answering — a lab measured
  3m34s of dead `307`s inside the default — and on how stale
  `unaccounted_node_pins` on `/admin/system` can be. Shorter is a tighter bound and
  more probes: one gateway fetch plus one `pin/ls` per active swarm, per process.
- **⚠️ Unpin ≠ erasure on a public network.** Once a CID is public it may have been
  fetched, cached, or re-pinned by other nodes and the DHT; unpinning removes *our*
  obligation to serve it but cannot guarantee erasure elsewhere. Treat every public
  pin as a **permanent public disclosure** — which is exactly why only
  already-public media is ever eligible. If an object must be provably unrecoverable,
  it must never have been public in the first place. Replicating **non-public** media
  is a separate tier with its own node and its own rules — see the next section.

### Checking a video for public S3 reference publication

A reference publisher checks the current PostgreSQL view before publishing a
generation and before each object read, including ranged requests. Use a fresh
read from the primary and match both values in the operator's approval record.

```sql
SELECT EXISTS (
    SELECT 1 FROM ipfs_public_reference_videos
    WHERE video_id = $1 AND master_key = $2
);
```

The view admits public, published videos with a listed, active owner. It excludes
soft-deleted or banned owners, moderation blocks, video passwords, DRM keys,
and videos marked sensitive or carrying a sensitive-content flag. It requires
the ready Vidra master for the video's current positive transcode generation.
A new transcode, a block or a change in visibility invalidates a previous match.

The deployment operator grants a dedicated reader SELECT on the view. The
publisher must also require explicit approval for the individual video and
generation, confine reads to the approved S3 objects, and deny a read when
either check fails or the database is unavailable. The view identifies a
generation. Verifying object versions and bytes is the publisher's responsibility.
Public IPFS peers can retain bytes they have received. A website's browser age
prompt cannot govern those copies.

### Serving an approved reference on a watch page

Install the reference playback bridge from the matching Vidra deployment release.
Mount its dedicated Unix socket directory read-only into the API and set
`IPFS_REFERENCE_PLAYBACK_SOCKET` to the absolute socket path inside that container.
Turn on `delivery_ipfs_enabled` in the advanced delivery settings. It defaults
to the value of `IPFS_ENABLED`, so a reference-only installation can enable
delivery while keeping the pinning worker off.
The bridge needs access to the native approvals, publication receipts and
the reference node's loopback, no-fetch gateway. Set `PUBLIC_BASE_URL` to the
public HTTPS origin and deploy the API. This integration works with S3 and
`IPFS_ENABLED=false`.

For an approved public native video, create a normal playback session. A
successful readiness check returns `ipfs_hls_url` alongside
`authoritative_hls_url`. The IPFS URL belongs to the public site and identifies
the video's current generation. GET and HEAD support HLS playlists and media,
including single byte ranges. Each read verifies eligibility and approval.
When a generation changes or an approval is withdrawn, a previous reference
URL returns 404. Bridge outages return 503 for that source. The player can
continue through the authoritative URL. Turning off `delivery_ipfs_enabled`
removes the reference from new watch sessions and makes existing reference URLs
return 404. Clear `IPFS_REFERENCE_PLAYBACK_SOCKET` and redeploy to remove the bridge.

`IPFS_VERIFIED_PLAYBACK=true` (default off) adds
`ipfs_verified {root_cid, path, gateway_path}` to a public, published, clear-media playback session when the reference ledger holds
a `pinned` root, under the frozen add parameters, for exactly the generation the
session serves, and that generation is still in `ipfs_public_reference_videos`.
That view matches only native generation keys
(`streaming-playlists/<video>/r<N>/master.m3u8` with N > 0), so an imported
(PeerTube) tree is never offered the field. No deployment overlay sets the
variable yet; wiring it into the reference profile is a follow-up change in
the deployment repo.
It costs one indexed ledger lookup (bounded at 400 ms) per such session; a
ledger error omits the field and the session plays as before. Without the
same-origin `/ipfs/` gateway the field is useless, so leave it off unless the
reference profile runs. `ipfs_hls_url` is unaffected.

### Reference origin (`api ipfs-reference-origin`)

The verified-playback reference node reads every block back from the bucket
through this subcommand. It serves an object only while the ledger approves it,
caches an approval for at most 10 s, and holds no Kubo credential. It is not
started by this repo's compose file: the vidra meta repo's reference profile
runs it from the api image. Its configuration loader reads only these
variables, and the container should be given nothing else (no signing key,
encryption keys, mail, OAuth or Redis settings):

- `DATABASE_URL` (required);
- `IPFS_REFERENCE_ORIGIN_ADDR` (required): the `ip:port` to listen on, a
  literal loopback or private IP. An unset, wildcard, hostname or public value
  is refused when the origin starts. Only the origin reads it; the api and
  worker ignore it. The port the node expects is 8785;
- `STORAGE_BACKEND`, and for `local` `STORAGE_LOCAL_ROOT`, for `s3`
  `STORAGE_S3_ENDPOINT`, `STORAGE_S3_READ_ENDPOINT`, `STORAGE_S3_BUCKET`,
  `STORAGE_S3_ACCESS_KEY`, `STORAGE_S3_SECRET_KEY`, `STORAGE_S3_REGION`,
  `STORAGE_S3_USE_SSL`, `STORAGE_S3_FORCE_PATH_STYLE`, with the same meanings
  as for the api;
- `LOG_LEVEL`, `LOG_FORMAT` (optional).

That list is what the origin's own code reads, not everything the process can
pick up. Libraries it links still honour their own environment: the Postgres
driver reads `PG*` variables (`PGPASSWORD`, `PGSSLMODE`, `PGHOST`, ...) and a
`.pgpass` / `PGPASSFILE` file, and Go's HTTP transport honours `HTTP_PROXY`,
`HTTPS_PROXY` and `NO_PROXY` for S3 requests. Do not set those in the origin
container unless you mean them to apply.

Least privilege:

- **Bucket.** The origin only reads, so give it a read-only bucket key (and
  mount local storage read-only), not the api's read-write one. Every read is
  one closed byte range of at most 1 MiB.
- **Database.** Give it its own Postgres login, not the api's `DATABASE_URL`.
  Migration 0203 creates the group role `vidra_ipfs_reference_origin`
  (`NOLOGIN`, no password); with 0204 it holds exactly what the origin uses:
  - `SELECT` on `ipfs_reference_objects`, `ipfs_reference_pins` and the view
    `ipfs_public_reference_videos` (the approval query). The view runs with its
    owner's rights, so the role needs no grant on the tables behind it;
  - `SELECT` on `ipfs_reference_budget_days`, written only through `EXECUTE`
    on `ipfs_reference_origin_add_budget_bytes`, which adds a delta >= 0 to
    today's (UTC) `enrolment` or `gateway` count, creating the row if needed.
    It cannot set or lower a count, nor touch `swarm`; overcounting can only
    tighten the cap;
  - `SELECT` on `instance_settings` and `settings_version` (the two limits, and
    the counter that says when to re-read them);
  - `USAGE` on schema `public` and `CONNECT` on the database.

  Nothing else: it cannot read `users` or any other table, and cannot write the
  ledger. Integration tests run the origin as a member of this group and pin
  that list. Roles are cluster-wide, so 0203 grants to an existing role of
  that name unchecked. 0204 checks it once: if it can log in, has any attribute
  (`SUPERUSER`, `CREATEDB`, ...) or belongs to another role, every grant above
  is revoked in this database with a `WARNING` (the table revokes protect;
  `PUBLIC` usually still grants `USAGE` and `CONNECT`), so the origin never
  listens. Fix the role and re-run 0203's and 0204's grants by hand. At start-up
  the origin refuses a login that owns (or may act as the owner of) anything in
  `public`, can write the ledger or counters, can read `users`, or does not
  inherit the group.

  Create the login yourself, as a superuser or the migrating user, and keep its
  password out of the repo:

  ```sql
  CREATE ROLE vidra_origin LOGIN PASSWORD '<a long random secret>';
  GRANT vidra_ipfs_reference_origin TO vidra_origin;
  ```

  Then point the origin's `DATABASE_URL` at `vidra_origin`. Leave the login
  `INHERIT` (the default): a `NOINHERIT` login gets none of the group's
  privileges. Without the role or its grants the origin cannot write its first
  byte count, so it never opens its listener.

  Three cases need care:
  - **The migrating user cannot create roles** (no `CREATEROLE`, not a
    superuser; common on managed Postgres). 0203 then skips the role and its
    grants with a Postgres `WARNING` the migration log does not show, and the
    deploy carries on, because the api and workers never use this role. Check
    with `SELECT 1 FROM pg_roles WHERE rolname = 'vidra_ipfs_reference_origin';`.
  - **A dump restored into a new cluster.** Roles are cluster-wide and `pg_dump`
    does not carry them. It does carry the grants, which fail with
    `role "vidra_ipfs_reference_origin" does not exist`. A plain `pg_restore`
    then exits 1 with everything else loaded. The meta repo's `restore.sh`
    treats this one error as a warning and carries on. `migrate up` succeeds,
    because 0203 is already recorded, and does not recreate the role. To avoid
    this, run the `CREATE ROLE` line below on the new cluster BEFORE restoring
    and the dump's grants apply as they are. If you already restored, run all
    four statements below.
  - **One cluster, several Vidra databases.** The group is shared, so a member
    can connect to each such database and read its reference tables and
    settings. Revoke `CONNECT` on the others from it, or keep them apart.

  To create the group and its grants by hand, in the Vidra database (the
  migration does the same; skip the `CREATE ROLE` if the role exists, and
  re-running a `GRANT` is harmless):

  ```sql
  CREATE ROLE vidra_ipfs_reference_origin NOLOGIN NOINHERIT;
  GRANT USAGE ON SCHEMA public TO vidra_ipfs_reference_origin;
  GRANT SELECT ON ipfs_reference_objects, ipfs_reference_pins, ipfs_public_reference_videos,
    instance_settings, settings_version TO vidra_ipfs_reference_origin;
  GRANT SELECT, INSERT, UPDATE ON ipfs_reference_budget_days TO vidra_ipfs_reference_origin;
  ```

  The `instance_settings` grant covers the whole table, not only the origin's
  two keys: it can read every runtime admin setting. That table holds no
  secrets by design (they stay in config or in their own tables). A dump made
  without `--create` does not carry `CONNECT` on the database; `PUBLIC` has it
  unless you revoked it.

The daily budget and the viewer ceiling come
from the `ipfs_reference` admin settings and apply without a restart. The
origin opens its listener only after its first write of today's byte counts to
Postgres succeeds, then writes them every 10 s and at shutdown.

## Private IPFS mirror tier (P19.P) — replication, not distribution

`IPFS_MIRROR_PRIVATE=true` opts the instance into replicating **non-public** media
(private + unlisted videos and all their derivatives, non-public playlist covers,
unlisted/deactivated-owner avatars & banners) to a **second, fully separate
swarm.key'd Kubo node** — never the public-mirror node. Quarantined content is
mirrored nowhere; DM attachments are never mirrored on any network. This tier is a
**durability/DR-replication surface (the STOR-05 story for non-public media), not a
playback path** — the failure mode is always "private content unreachable", never
"private content public".

**Config (supersedes the old guard).** The shipped v1 used
`IPFS_MIRROR_PRIVATE ⇒ IPFS_CLUSTER_API_URL` as a proxy for "private infra exists";
that guard is **replaced** by the correct, stricter shape:

| Env | Meaning |
|-----|---------|
| `IPFS_MIRROR_PRIVATE=true` | master opt-in; **requires** `IPFS_PRIVATE_API_URL`. |
| `IPFS_PRIVATE_API_URL` | RPC of the **dedicated** private-swarm Kubo. `== IPFS_API_URL` is a hard boot error (`refusing to dual-home`). Allowed with `IPFS_ENABLED=false` (private-only tier). |
| `IPFS_PRIVATE_CLUSTER_API_URL` / `IPFS_PRIVATE_CLUSTER_TOKEN` | optional IPFS Cluster REST + auth token (secret — redacted, never logged/committed) for multi-node replication on the private swarm. |
| `IPFS_PRIVATE_ADD_TIMEOUT` / `IPFS_PRIVATE_PIN_CONCURRENCY` | per-network worker tuning (inherit the public defaults). |

There is **deliberately no `IPFS_PRIVATE_GATEWAY_URL` knob** — not having it is the
guarantee that a private CID is never emitted with a gateway URL. Private CIDs never
appear in any API response (`ipfs_pinned`/`ipfs{}` stay public-network-only signals);
viewer serving of private/unlisted media is unchanged, straight from the authoritative
local/S3 store through the authenticated app API.

**Node configuration (the private Kubo).** Run it fail-closed and quiet — the
`ipfs-private` compose profile does this for dev; production keys are operator-managed:

- `LIBP2P_FORCE_PNET=1` — the daemon **refuses to boot** without a `swarm.key`
  (fail-closed: keyless never means "fell back to the public network").
- Default bootstrap **cleared** (`ipfs bootstrap rm --all`) — you self-manage peers;
  `Routing.Type=none` (explicit peering only, no DHT) + `Provide.Enabled=false`
  (no content announcements) keep even the private swarm from advertising CIDs.
- `Gateway.NoFetch=true`, gateway **bound internally / never host-published** — no
  public gateway route exists for this node. If DR tooling ever needs gateway reads,
  that is an infra decision (reverse-proxy auth) outside the app contract; the app
  never links to it.

The dedicated private integration workflow adds a fresh real MP4 to one keyed
node, replicates and compares it byte-for-byte on the second keyed node, and then
proves a keyless public node cannot connect to the PNet or retrieve its CID.

**swarm.key custody — the operational realities (accept these before enabling):**

- **Generation** (dev convenience only; prod keys are operator-made): a 32-byte
  pre-shared key under the PNet header, e.g.
  ```bash
  printf '/key/swarm/psk/1.0.0/\n/base16/\n' > swarm.key
  od -A none -t x1 -v /dev/urandom | head -c 64 | tr -d ' \n' >> swarm.key
  printf '\n' >> swarm.key
  ```
  Place it at `$IPFS_PATH/swarm.key` on the node.
- **Distribution is manual.** The **same** key must be copied to **every** node in the
  private swarm (and every cluster peer). Peers holding different keys cannot talk.
- **Possession = full membership.** There is **no per-node revocation** and no online
  rotation — holding the key is complete network access, full stop. Treat it like a
  root credential.
- **Rotation = new key + coordinated full restart.** To rotate you generate a new key,
  distribute it to every node, and restart them together; nodes straddling old/new keys
  are partitioned until they all match. Plan a maintenance window. (These are
  community-acknowledged gaps in LibP2P PNet, not a Vidra limitation —
  [kubo experimental-features](https://github.com/ipfs/kubo/blob/master/docs/experimental-features.md),
  [identity/revocation discussion](https://discuss.ipfs.tech/t/discussion-identity-revocation-and-node-roles-in-private-ipfs-networks/20247).)
- **Secrets hygiene.** `swarm.key` and `IPFS_PRIVATE_CLUSTER_TOKEN` are secrets:
  redacted in logs, **never committed** (the compose profile references a gitignored
  key-file path; `deploy/ipfs-private/*.key`, `swarm.key`, `cluster-secret`, `*.peerid`
  are `.gitignore`d), and distributed out-of-band.

**What breaks by design (this is correct, not a bug):**

- Public gateways (`ipfs.io`, `dweb.link`, …) can **never** resolve a private-swarm CID.
- External pinning services **cannot join** — they aren't keyed into the swarm.
- Cross-instance replication is limited to peers you explicitly key in; there is no
  federation-wide private fetch. NAT traversal/AutoRelay behave differently on PNet —
  irrelevant for a LAN/VPC cluster, a consideration if peers span NATed sites.
- **Unpin behaves better than on the public network.** Inside a closed, un-announced
  swarm there is no public DHT to have leaked the CID and no outside node that could
  have cached it, so unpin + `ipfs repo gc` on the keyed nodes is effective removal
  (contrast the public "unpin ≠ erasure" caveat above).

**DR-restore from the private pinset.** The private pinset is re-derivable exactly like
the public one — PostgreSQL + the authoritative blob store remain the only backup. After
a private-node loss / fresh node / restore, re-seed and re-pin the non-public tier:

```bash
# Re-arm dead-lettered pins + seed a pin intent for every private-eligible object
# that has no ledger row, scoped to the private swarm. Idempotent (a second run
# enqueues zero). Admin-only, audited (admin.ipfs.reconcile).
POST /api/v1/admin/ipfs/reconcile?network=private
```

Watch progress and node/cluster health at `GET /api/v1/ipfs/status` — the additive
`networks.private` block reports `{enabled, node_reachable, cluster_enabled,
cluster_reachable, pins{by state}, by_class[]}` independently of the public block.
Omit `?network=` to reconcile both swarms; pass `network=public` for the public tier
only.

## Malware scanning — the posture you have to choose

Scanning is **derived from `CLAMAV_ADDR`**. Setting it turns scanning on; there
is no separate enable flag (`MALWARE_SCAN_ENABLED` is deprecated, still noticed
for one release so boot can warn you about it).

There are exactly three postures and the middle one is not a posture, it is an
accident:

| `CLAMAV_ADDR` | `MALWARE_SCAN_MODE` | What the instance does |
| --- | --- | --- |
| set | `fail-closed` (default) / `fail-open` / `quarantine` | Every user-supplied file is scanned. `clamav` component `ok`. |
| **unset** | **anything but `disabled`** | **Refuses every ingestion route with `503 scanner_not_configured`.** `/instance` reports uploads and imports unavailable; the `clamav` component reads `degraded` and the instance status degrades. |
| unset | `disabled` | Ingests unscanned, on purpose. Boot WARNs; one `system.malware_scan.disabled` audit row per boot. `clamav` component `not_configured` with an honest sentence. |

`disabled` **together with** `CLAMAV_ADDR` is refused at boot: you have both wired
a daemon and declared that nothing is scanned, and resolving that silently in
either direction picks a security posture nobody chose.

### What is scanned

Everything a person uploads: the direct and resumable video upload paths, source
replacement, URL imports and channel syncs, custom posters, caption tracks,
playlist covers, user and channel avatars and banners, instance branding, DM
attachments and account-import archives. The small in-memory files are scanned
**before** they are stored, so a refused avatar never reaches the object store at
all; a video original is stored first (it is too large to buffer) and its bytes
and `video_files` row are dropped on an INFECTED verdict.

Derived artefacts are exempt because their input was already cleared:
server-generated storyboards, transcoder renditions, the frame-pick poster, and
Whisper transcripts.

### What the fallback modes mean

An INFECTED verdict always refuses, in every mode. `MALWARE_SCAN_MODE` only
decides what happens when the scan **cannot complete** — clamd unreachable,
wedged past `CLAMAV_TIMEOUT`, or answering garbage:

- `fail-closed` (default) — the file is refused.
- `fail-open` — the file is stored/published unscanned. This writes one
  `content.upload.malware_scan_skipped` audit row per file, with the reason class
  `scanner_unavailable`. Before that row existed, an instance that ran a week
  through a scanner outage had no durable record of which media went out
  unchecked.
- `quarantine` — a video is parked in `quarantined` for moderator review. The
  object classes that have **no moderation queue** — avatars, banners, playlist
  covers, caption tracks, account archives — fall back to **fail-closed** and
  refuse. An avatar cannot be "held for review", and silently storing it would be
  the mode not working.

### What the creator sees

One neutral sentence everywhere, with the stable code `safety_scan_rejected`:

> This file was rejected by the instance's safety scan.

It appears as a 422 on the synchronous routes, as the upload session's
`failure_reason` (state `failed`, never `completed`), and as the import job's
`error`. The signature and the scanner's name never reach the creator — telling
them "malware" tells an attacker their probe worked. The verdict is in the audit
row (`content.upload.malware_rejected`, with `outcome=infected|scan_limit|scan_error`) and,
under quarantine, on the moderation-queue entry.

When ClamAV reports an inspection limit, Vidra records `outcome=scan_limit`
and refuses publication in every scanning mode. The creator and authorized
moderation staff retain their existing private access to a failed first
upload. A refused replacement leaves the previously published file in place.

A rejection is **terminal**: the finalize and import workers dead-letter it
immediately rather than walking the retry ladder, because attempt five gets the
same answer as attempt one and in the meantime the creator watches a spinner.

### Diagnosing it

`GET /api/v1/admin/system` carries a `clamav` component. It reports `ok`,
`down` (configured and unreachable — the sentence names the policy in force and
therefore what is happening to ingestion right now), `degraded` (no scanner, no
opt-out) or `not_configured` (the declared opt-out). It never prints
`CLAMAV_ADDR`: an internal host on an admin page is free reconnaissance.

`GET /api/v1/admin/infrastructure`'s `malware_scan` row is static config and says
which of the three postures is in force.

### Upgrading from the old flag

- You had `MALWARE_SCAN_ENABLED=true` → delete it; `CLAMAV_ADDR` alone keeps
  scanning on.
- You had `MALWARE_SCAN_ENABLED=false` → delete it **and** set
  `MALWARE_SCAN_MODE=disabled`, or the instance will refuse every upload. This is
  the one upgrade that changes behaviour if you do nothing, and it is deliberate:
  the old default published unscanned media silently.

## Restore drill

Quarterly: restore the latest DB dump + media snapshot into a throwaway stack,
run `make migrate-up`, boot the api, and verify `/readyz` is 200 and a known
video plays. A backup you have never restored is not a backup.

## Observability surfaces (P17)

All opt-in and zero-cost when disabled.

- **Structured logs**: `LOG_LEVEL` (`debug|info|warn|error`) + `LOG_FORMAT`
  (`json` prod / `text` dev). One `slog` line per request with `request_id`,
  `correlation_id`, and (with tracing on) `trace_id`/`span_id`. Request logs use
  the Echo route template (or URL path for an unmatched route), never the raw
  query string: OAuth codes/state, playback tokens, searches, signed URLs, and
  future secret parameters therefore cannot leak through the URI field. The
  `TestNoSensitiveLogKeys` / `TestNoForbiddenLogging` guards in `make ci` prevent
  unsafe logging primitives and known sensitive structured keys; they cannot
  prove that arbitrary error/message values are safe.
- **Metrics** (`METRICS_ENABLED=true`): Prometheus RED metrics at **`GET /metrics`**
  (`vidra_http_requests_total`, `vidra_http_request_duration_seconds` labelled by
  method / route template / status class — bounded cardinality, no ids or raw
  URLs) plus a `vidra_queue_depth{queue,state}` gauge and the connection-pool
  series `vidra_db_pool_total_conns` / `_idle_conns` / `_acquired_conns` /
  `_max_conns` with `vidra_db_pool_empty_acquires_total` and
  `vidra_db_pool_acquire_wait_seconds_total`, and
  `vidra_federation_inbound_actor_fetch_refused_total{reason}`: federation
  inbox requests whose actor fetch was refused before the network. It counts
  REQUESTS, not distinct fetches: concurrent requests naming one actor share a
  fetch, and each refused one counts. `reason` is one of `host_budget`,
  `domain_budget`, `global_rate`, `domain_cap`, `global_cap`,
  `followed_ceiling` or `blocked_host`. On the wire, a request whose
  signer could not be fetched for any of the limit reasons is answered
  **429** with `Retry-After: 60` and `Cache-Control: no-store`, which tells the
  peer "later" rather than "rejected" and shows up here in the refusal counter.
  What the peer then does is not established: PeerTube counts any non-2xx
  answer as a failed delivery against the follow, and nothing shows it honours
  `Retry-After`; `blocked_host` is answered 202 and
  a signature that does not verify 401, as before. One exception: a limit
  refusal while re-fetching the key of an actor already cached (a signature
  that failed against the cached key) is counted here but still answered 401,
  because the verifier reports every signature it could not verify as one
  refusal. A steady `host_budget` or
  `global_cap` rate is expected under abuse. A rise while a peer you follow
  reports delivery failures is worth a look.
  `vidra_image_normalize_refused_total{reason}` counts avatar, banner and logo
  uploads that were refused instead of being re-encoded for storage: `too_large`
  (pixel dimensions, 413), `unsupported` (not a JPEG, PNG or still WebP, or
  undecodable, 415), `busy` (the shared decode-memory budget stayed full for the
  3 s wait, 503 with `Retry-After`), `account_in_flight` (a second upload while
  the same account's first was still being processed, 429 with `Retry-After`),
  `error`, or `panic` (an unexpected panic while re-encoding, recovered and
  logged at ERROR with its type and a stack; any non-zero rate is a bug to
  report). A sustained `busy` rate means image decoding is the bottleneck on
  this host — watch this counter for it: `busy` is expected backpressure and is
  logged at WARN, not ERROR. The in-flight limit is per API process, not per
  deployment. The endpoint is
  unauthenticated and lives at the root like the health probes — **network-scope
  it** (internal Prometheus scrape only), do not expose it publicly. It is
  intentionally omitted from the public OpenAPI contract (an ops surface).
  With federation off, an ActivityPub fetch or inbox delivery is answered 503
  (a 404 would make PeerTube delete its copy of the actor or video), so such an
  instance shows those refusals in the `5xx` status class even though each is
  logged at WARN, not ERROR.

  The pool series is the one to watch before adding a replica. `_acquired_conns`
  pinned at `_max_conns` with a rising `rate(vidra_db_pool_empty_acquires_total)`
  means requests are queueing for a connection rather than for the database —
  that is `DB_MAX_CONNS` being too small for this process, not PostgreSQL being
  slow, and the two have opposite fixes. Each process exports its own; the sum
  across processes is what PostgreSQL's `max_connections` has to cover.
- **Health probes**: `GET /healthz` is dependency-free liveness (is the process
  up). `GET /readyz` is the load balancer's question — *should I send this
  instance traffic* — and answers it deliberately narrowly:

  | Condition | HTTP | `status` |
  |---|---|---|
  | everything reachable | 200 | `ok` |
  | Redis down, PostgreSQL up | 200 | `degraded` |
  | PostgreSQL down | 503 | `unavailable` |
  | SIGTERM received, listener still open | 503 | `draining` |

  **Only PostgreSQL takes a replica out of rotation.** It is the system of
  record; without it nearly every route is a 500. Redis does not, because every
  rate limiter fails *open* on a Redis error and the rest of its users are
  caches — and because all replicas share one Redis, 503ing on it would empty
  the whole fleet from the load balancer at the same instant, turning a partial
  loss of rate limiting into a total outage. The body still names the down
  component either way; `vidra status` renders it as a ⚠.

  The result is cached for ~2s, so polling `/readyz` from a dozen balancers and
  uptime checks costs the same pooled DB connection as polling it from one.
- **Tracing** (`OTEL_ENABLED=true`): OTLP spans for HTTP requests, PostgreSQL
  queries, Redis commands, and outbound HTTP (federation/import/whisper/atproto),
  with inbound + outbound W3C `traceparent` propagation. Run a local backend with
  `docker compose --profile core --profile otel up` and set
  `OTEL_EXPORTER_OTLP_ENDPOINT=otel-collector:4317`; view traces at
  http://localhost:16686 (Jaeger).
- **Admin dashboards**: `GET /api/v1/admin/system` (build/uptime/dependency
  health) and `GET /api/v1/admin/jobs` (per-queue depth + oldest-pending age +
  recent failures) back the admin ops pages. A rising `oldest_pending_age_seconds`
  or growing `pending` is the stuck-worker signal; dead-lettered jobs appear as
  `failed` + in `recent_failures`.

There is intentionally no administrator-facing System Logs API yet. Stdout is
the canonical deployment log stream. Before records can be copied into a
searchable multi-instance sink, Vidra needs a central recursive value sanitizer
and record-size bound, a non-blocking bounded writer with a drop metric and no
recursive self-logging, and independent retention/pruning. Never expose current
raw `slog` values through a database, file reader, or process-local ring buffer.
See `docs/operational-observability-phase1.md` for the staged design.

## Federation — what an instance block does, and what an unblock undoes

An instance block (`POST /api/v1/admin/instances/blocked`) is a refusal to
receive **and** a refusal to send, and the two halves recover differently. Know
which is which before you lift one and expect the conversation to be whole.

**Inbound is gone for good.** An activity from a blocked domain is answered
`202` and dropped. The remote considers it delivered and will never resend it,
so no unblock brings it back. The refusal is not silent on THIS side: each one
writes an audit row `federation.inbox.rejected` carrying the domain and nothing
else, which is how you tell a block that is working from a peer that stopped
talking.

**One inbound activity gets an answer: a `Follow`.** A follow request refused
because the sender's instance is blocked is answered with a signed `Reject` —
the same activity, in the same shape, that a creator's manual rejection sends —
so the person who asked ends in a terminal, visible `rejected` state instead of
watching a request sit at "pending" forever. That `Reject` is delivered **while
the block still stands**; a block must not swallow the message that says "no",
for the same reason it does not swallow an `Undo`. Nothing else from a blocked
instance produces any outbound activity, so the block still tells a peer nothing
about your content, your users, or who else you federate with. A blocked sender
may re-follow after you lift the block; that is one deliberate act on their
side, and it mints a fresh Follow.

**Outbound is held, not lost.** A delivery whose destination is blocked when it
comes due is CANCELLED with its payload intact — never sent, never retried,
`last_error = cancelled: destination instance is blocked`. Cancellation is
**lazy**: it happens when a delivery next comes due, not at the moment you block,
so expect a short tail of rows moving after the block lands.

`GET /admin/system`'s `federation` component counts these apart from dead
letters, and the distinction is the whole point:

| detail field | what it means | what to do |
|---|---|---|
| `dead_lettered` | walked the entire retry ladder and never landed | a peer you WANTED to reach is unreachable — investigate it |
| `cancelled_by_policy` | never sent, because you blocked the destination | nothing; they go out if you unblock |

`cancelled_by_policy` does not degrade the component and is absent entirely when
it is zero. If you see the count and do NOT recognise the block, list it with
`GET /admin/instances/blocked`.

**Unblocking resumes the outbound half, selectively.** `DELETE
/api/v1/admin/instances/blocked/{domain}` re-enqueues the deliveries cancelled
inside that block's own window (up to 500 per unblock; the remainder stays
cancelled, and the log line says how many were requeued). What comes back:

- **`Delete` and `Accept`, always.** A `Delete` can only reduce what a remote
  holds, and its absence leaves them serving something you removed; an `Accept`
  strands a follow you already granted.
- **`Create`/`Update` of a VIDEO, only if that video is still public, still
  published, and its channel still has ActivityPub enabled.** The payload is a
  snapshot taken when it was queued; a video that went private in the meantime
  must not be published to a remote server by a message the block delayed.
- **`Create`/`Update` of a COMMENT, on the same terms plus the comment's own.**
  The comment must still exist, must not be a tombstone (an account deletion
  empties the body and keeps the row), and must be locally authored — this
  instance never re-broadcasts a comment signed by another server.
- **Nothing else.** An unrecognised activity type is not replayed on a guess.

A percent-encoded host works in the path, which matters for a `host:port`
domain: `DELETE /admin/instances/blocked/peer.example%3A8080`.

### Channel handles the one-namespace migration renamed

Accounts and channels share one handle namespace (migration 0142). On an
instance that predates it, a channel whose handle collided with an account's
username was RENAMED by the migration — the account keeps the name, because a
username is a sign-in identifier and renaming it would lock someone out.

The renamed channel is called **`<name>_channel`**, then `<name>_channel2`,
`<name>_channel3` and so on if that is taken. Migration 0143 moved this rule
onto the same alphabet `POST /api/v1/channels` accepts (letters, digits and
underscore, 3–30 characters), and re-renamed anything 0142 had already minted as
`<name>-channel[-N]`: a hyphen made a handle the instance's own create form
would refuse, so an operator could not retype or re-create the name their own
migration had given them.

What that means for you, per audience:

- **Humans**: every previous name — the original, and the interim `-channel`
  one if your instance passed through 0142 before 0143 — answers `301` to the
  current handle for a year from the rename. After that it stops resolving.
- **Peers**: the ActivityPub actor `id` does **not** move, ever. It is frozen on
  the name the channel held when 0142 ran, because peers hold that id in their
  follow rows and their cached actors, and an id that changes underneath them is
  an actor that silently ceases to exist. `preferredUsername`, the profile URL
  and the `301` follow the rename; `id`, `inbox`, `outbox`, `followers` and
  `publicKey.id` do not.
- **Your ledger**: each rename writes `content.channel.handle_renamed` with both
  names, and a `cause` in the metadata (`handle_namespace_backfill` for 0142's,
  `handle_validator_alphabet` for 0143's).

To find out whether any of your channels were renamed:

```sql
SELECT resource_id, reason, metadata ->> 'cause'
FROM audit_log
WHERE action = 'content.channel.handle_renamed'
ORDER BY occurred_at DESC;
```

Tell the affected creators. Their old links keep working for a year and their
federated identity is untouched, but the handle they publish to their audience
has changed.

### Inbound-path actor fetch limits

Verifying an inbox POST's signature may fetch the signer's actor document.
Those fetches are bounded by the limits below. They are **compile-time
constants** in `internal/federation/actor_fetch_gate.go`: fixed per release,
held in memory **per process** (N API replicas means N independent sets), and
**not tunable** by env var or admin setting. Fetches a local user's action
causes (a follow, a search, a delivery) are not counted against them.

| Limit | Value | Constant |
|---|---|---|
| Per host: token bucket (host normalised for case, trailing dot, port) | burst 10, refill 1 per 30 s | `inboundHostBurst`, `inboundHostRefill` |
| Per registrable domain (eTLD+1; IPv4 /24, IPv6 /48 for an IP literal) | burst 20, refill 1 per 15 s | `inboundDomainBurst`, `inboundDomainRefill` |
| Per registrable domain: fetches in flight | 4 | `inboundDomainMaxInflight` |
| Global rate, uncached actors only | burst 64, refill 1 per 200 ms (5/s) | `inboundGlobalBurst`, `inboundGlobalRefill` |
| Global: fetches in flight | 32 | `inboundMaxInflight` |
| Key re-fetch of a cached actor, and retry of an actor that failed to resolve | once per actor URL per 5 min | `actorFetchCooldown` |
| Followed actor (accepted follow of that exact actor) admitted past the limits above: its own ceiling | burst 120, refill 1 per 500 ms (2/s); 16 in flight | `inboundBypassBurst`, `inboundBypassRefill`, `inboundBypassMaxInflight` |
| "Is it followed?" lookup when a limit would refuse | 2 s timeout, 8 concurrent; slower or none free counts as not followed | `followedLookupTimeout`, `maxFollowedLookups` |
| Entries held per tracking map | 10,000 (trimmed to 9,000) | `maxActorFetchEntries`, `evictActorFetchTo` |

A key refresh of a cached actor spends the host and domain buckets and both
in-flight caps, but not the global rate bucket. A refusal is counted on
`vidra_federation_inbound_actor_fetch_refused_total{reason}` (see
Observability above).

Peer signing keys are also held to a policy
(`internal/httpsig.CheckKeyPolicy`): an RSA key under **2048 bits**
(`MinRSABits`) or over **8192 bits** (`MaxRSABits`), or whose exponent is even,
below 3 or wider than 31 bits, is refused, and a signature from it does not
verify.

## Production deployment notes

The reference deployment is one host per environment behind a TLS proxy — see
[`deploy/README.md`](../../deploy/README.md). Backend-specific fail-secure rules
enforced at boot in `VIDRA_ENV=production`:

- Refuses the dev `JWT_SECRET`; requires a strong secret.
- Refuses `DEV_MAIL_CAPTURE_ENABLED`.
- Requires `FEDERATION_KEY_KEK` when `FEDERATION_ENABLED=true` (actor private keys
  are envelope-encrypted at rest); likewise set `MFA_KEY_KEK` for TOTP secrets.
- Marks auth cookies `Secure`; `PUBLIC_BASE_URL` / `CORS_ALLOWED_ORIGINS` must
  match the public domains.
- Keep `HTTP_IMPORT_ALLOW_PRIVATE_URLS=false` (the SSRF guard) — it is a dev/e2e
  escape hatch only.
  With it false, every federation fetch is https-only, and the scheme is
  checked **before** the remote-actor cache is read: a remote actor cached
  with a plain `http://` URL (stored before the rule, or while the escape
  hatch was on) no longer resolves. An inbox delivery it signs is answered
  401, and any local action that has to resolve it fails. This is
  deliberate; cached rows get no exception
  (`TestCachedHTTPActorIsRefusedInProductionAndResolvesOutsideIt`). To see
  whether it affects you, count them (read-only):

  ```sql
  SELECT count(*) FROM remote_actors WHERE actor_url LIKE 'http://%';
  ```

  Zero means nothing is affected. A non-zero count is that many cached
  remote actors this instance can no longer verify or reach; they recover
  only if the peer serves them over https.

Health/readiness for orchestrators: `GET /healthz` (liveness) and `GET /readyz`
(503 until PostgreSQL + Redis are reachable). See the top-level
[`README.md`](../README.md) for the full env-var and endpoint reference.

## Single sign-on (OIDC) — the one family of settings compose cannot allow-list

`vidra-core`'s compose `environment:` map is an explicit allow-list: a key it
does not name cannot reach the container, however faithfully `--env-file`
carries it. That is deliberate — an unsettable key is a bug somebody notices —
and it works for every setting except this one, because the names of the
per-provider OAuth variables are **derived from your own provider list**:

```
OAUTH_PROVIDERS=okta        →  OAUTH_OKTA_ISSUER, OAUTH_OKTA_CLIENT_ID,
                               OAUTH_OKTA_CLIENT_SECRET, OAUTH_OKTA_SCOPES
OAUTH_PROVIDERS=corp-sso    →  OAUTH_CORP_SSO_*   (dashes → underscores, uppercased)
```

No allow-list can name a key whose name it does not yet know. The A05
acceptance run measured what that cost: with all four variables in a filled env
file, `docker compose config` delivered exactly **one** of them —
`OAUTH_PROVIDERS` — and the api then refused to boot for the missing three. The
only fix inside the allow-list was to hand-edit a tracked compose file inside a
checkout pinned **detached** at a release tag.

So the `api` and `worker` services read one **optional** env file, scoped to
that family and nothing else:

```
cp vidra-core/env/oauth.env.example vidra-core/env/oauth.env
# fill in the per-provider values, then set OAUTH_PROVIDERS in your MAIN env
# file (env/production.env) — that key still goes through the allow-list
```

`required: false` (Compose ≥ 2.24 long syntax, the same floor the production
overlay's merge tags already assume) is what makes it safe to ship
unconditionally: **with no such file the render and the boot are byte-for-byte
what they were.** `environment:` wins over `env_file:`, so nothing in the
compose file can be silently overridden by dropping a file beside it, and the
values are read as literal `KEY=VALUE` — not compose substitution — so a `$` in
a client secret needs no escaping.

`env/oauth.env` holds client secrets. It is gitignored (`env/*.env`); only the
`.example` is tracked. Never commit a filled one.

Two things worth stating because an operator would otherwise learn them the
hard way:

- **An incomplete provider is a boot failure, not a degraded login.** A name in
  `OAUTH_PROVIDERS` with no issuer, client id or client secret refuses to start
  and reports every missing variable at once. `PUBLIC_BASE_URL` becomes required
  (https in production) as soon as the list is non-empty, because the redirect
  URI is derived from it server-side and never from a request parameter. Register
  `<PUBLIC_BASE_URL>/api/v1/auth/oauth/<name>/callback` with each provider.
- **A provider's word about an email address does not link an account.** An
  id_token whose address matches an existing local account is refused with
  `email_conflict`, verified or not; accounts are matched by the issuer-scoped
  subject, and connecting a provider is something the account holder does from
  Settings › Connected logins while signed in. Configuring two providers
  therefore does not make either one a route into the other's accounts — which
  it was, including into the owner's, before this rule. A provider sign-in also
  goes through the account's second factor, exactly as a password sign-in does.

With `OAUTH_PROVIDERS` unset the login routes answer a typed **503
`oauth_not_configured`**; a name that is not in a non-empty list is a 404.

## Running more than one api instance

Several `vidra-core` api instances can share one PostgreSQL. What makes that safe
is two mechanisms, and it is worth knowing which does what:

**Queue work is leased.** Every durable queue claims rows with
`FOR UPDATE SKIP LOCKED` and pushes the row's due time forward by a lease
(30 minutes), which the owning worker renews every 5 minutes while it works. Two
instances therefore never claim the same job, and an instance that dies stops
renewing so its rows return to the queue by themselves — no boot-time requeue and
no assumption about which instances are alive. More instances mean more transcode,
import, caption and delivery throughput.

**Singleton sweeps are leader-elected.** The workers that sweep rather than claim
(media garbage collection, the content-hash backfill, scheduled publish, the
transcode-hold sweep, the upload sweeper, the live watchdog, the search and IPFS
reconcilers, operational-job retention, search-outbox retention, the E2EE
sweep) each walk a table or a bucket and act on what they find, so running them
everywhere duplicates work — and media GC deletes. They are gated on a
PostgreSQL advisory lock held on a dedicated connection: exactly one
instance runs them, and the lock is released by the server itself when that
instance dies. Leadership moves within ~15 seconds.

Media GC additionally carries its own rails — an enable flag, a dry-run-first
first sweep, an orphan-ratio breaker and the bucket-ownership marker — because
leadership only decides *how many* instances sweep, not whether the sweep is
right. See [Media garbage collection](#media-garbage-collection--the-job-that-deletes).
Each instance spends its own first-sweep dry run, so a leadership move re-arms
that rail on the new leader.

### Connection budget — the thing that breaks first

Every process opens its own pgx pool of up to `DB_MAX_CONNS` (default 10)
connections. PostgreSQL's `max_connections` is server-wide. **The number that has
to fit is `DB_MAX_CONNS` × processes**, and processes means api replicas *plus*
worker replicas — the `worker` service merges the same `x-api-env` anchor, so it
gets the same pool size.

At the defaults, one all-in-one process needs 10 of a stock server's 100. An
api + worker split needs 20. Three api replicas and three workers need 60, and a
managed plan capped at 25 or 40 connections is exceeded well before that. The
failure is not gradual: it is `FATAL: sorry, too many clients already` on
whichever process connects *last*, which during a rolling deploy is the new one —
so the deployment that fails is the one you just started, and the one still
running looks fine.

Lower `DB_MAX_CONNS` per process rather than chasing `max_connections`, which on
a managed plan you usually cannot move. Two rails exist to keep that honest:

- `DB_MAX_CONNS` must be **at least 2**, and the api refuses to boot below it. On
  any role that runs workers the singleton-cron elector checks one connection out
  of this pool and holds it for as long as that instance is the leader (that is
  what makes the advisory lock release itself on death), so a pool of 1 would
  leave nothing to run queries on — and the symptom is every request hanging on
  connection acquire, with no error anywhere.
- `vidra doctor` reads your server's actual `max_connections` and prints the
  arithmetic, warning when the pool is tight for more than one process. It never
  fails a run: a small pool is a legitimate configuration, and doctor cannot see
  how many processes you are running.

`vidra_db_pool_empty_acquires_total` on `/metrics` is how you tell whether a
smaller pool is actually costing anything: it counts the acquires that had to
wait because every connection was checked out.

`DB_MIN_CONNS`, `DB_CONN_MAX_LIFETIME` and `DB_CONN_MAX_IDLE_TIME` come with the
same defaults the pool always had (1, 1h, 30m). The lifetime is what lets a
failover, a rotated credential or a connection-pooling proxy take effect without
restarting the process.

### Rolling restarts — `/readyz` and the drain delay

`/readyz` returns 503 as soon as SIGTERM is received, **while the listener stays
open**. That gap is what `HTTP_DRAIN_DELAY` (default `0`) is for.

A load balancer finds out a replica is going away by *polling* readiness. With no
delay the sequence is: last health check passes → listener closes → the requests
already in flight toward this replica are refused. With one, readiness goes red
first, the balancer takes the instance out of rotation, and only then does the
socket close on traffic nobody is routing any more.

Set it to at least **twice your health-check interval** — more if your balancer
requires several consecutive failures before it acts. It is spent *before* the
`HTTP_SHUTDOWN_TIMEOUT` drain of in-flight requests, not out of it, so the two add
up; under Docker both have to fit inside the container's `stop_grace_period`
(10s by default) or SIGKILL ends the argument. A second SIGTERM ends the wait
early, so an operator in a hurry does not have to escalate to SIGKILL.

Zero is the right value for a single-node install: nothing is making routing
decisions about it, so the wait would only slow the restart down. Nothing changes
for an install that does not set it.

### Behind a load balancer

Putting a balancer in front of several replicas adds four concerns the sections
above do not finish: what the balancer should poll, whose address a request
appears to come from, where rate-limit state lives, and how an admin change
reaches the replicas that did not serve it.

**Poll `/readyz`, and give the drain delay time to work.** `/readyz` answers the
balancer's question — "should I send this instance traffic?" — and only
PostgreSQL takes an instance out of rotation. A Redis error does not: every rate
limiter fails open on one (the request is served, with `rate limiter
unavailable, failing open` in the logs), and all replicas share the same Redis,
so a readiness probe that 503ed on Redis would take **every** replica out of
rotation at once — turning a partial loss of rate limiting into a total outage.
Redis trouble shows up as a degraded component in the response body, under a
200. On SIGTERM `/readyz` flips to 503 (body `"status": "draining"`) while the
listener stays open; size `HTTP_DRAIN_DELAY` to at least twice the balancer's
polling interval — more if it wants several consecutive failures — so every
balancer observes the 503 before the socket closes. The mechanics are in
[Rolling restarts](#rolling-restarts--readyz-and-the-drain-delay). Probe results
are cached for 2 seconds server-side, so several balancers polling aggressively
share one probe rather than each spending a database round trip.

**Name the balancer in `TRUSTED_PROXY_CIDRS`, or every visitor becomes one IP.**
The api takes the client address from `X-Forwarded-For` by walking the chain
from the *right* and stopping at the nearest untrusted hop; trusted is loopback
+ RFC1918/ULA + link-local (the compose network and anything on the host) plus
whatever `TRUSTED_PROXY_CIDRS` names — comma-separated CIDR blocks, and a bare
IP without a prefix length is refused at boot (write `/32`). The walk is what
keeps the header from being attacker input: a public client that invents an
`X-Forwarded-For` is itself the nearest untrusted hop, so it is keyed on its
real socket address. Without that, one header would let any caller pick its own
identity for every per-IP budget on the instance — login, the contact form, the
video-password unlock — and for anonymous view counting, which keys on the
(hashed) client IP too.

A balancer on a public address is untrusted by default. That fails safe — nobody
behind it can forge an address — but the walk then stops *at the balancer*, so
every request appears to come from the balancer's own IP: all visitors collapse
into one shared rate-limit bucket (one visitor's failed logins spend everyone's
auth budget — the symptom is spurious 429s under any real traffic) and every
anonymous view shares one viewer key. Listing the balancer's network is the
deliberate act that fixes it. Never list a network the operator does not
control: a whole cloud range trusts every other tenant in it to write truthful
headers, which is exactly the spoofing hole the walk exists to close.

**Rate limits are shared through Redis — or silently multiplied by N.** With
`RATE_LIMIT_ENABLED=true` (the default) every limiter counts in the shared
Redis, so N replicas enforce one global budget and it does not matter which
replica the balancer picks. Two departures from that:

- A Redis error makes the limiters fail *open* on every replica at once (see
  above). The failure mode is "no rate limiting", never "each replica counts
  locally".
- With `RATE_LIMIT_ENABLED=false` the general, auth and media budgets do not
  exist at all, and the handful of endpoints that refuse to run unthrottled —
  the video-password unlock, the contact form, the admin mail probe, remote
  search resolution — fall back to per-process in-memory counters. Each replica
  keeps its own count, so those budgets silently multiply by replica count: the
  contact form's 1 request per IP per hour becomes N, spent from whichever
  counter the balancer happens to route to.

**An admin change reaches the other processes within about ten seconds.** The
instance settings overlay, the instance documents (ToS/privacy links, homepage
markdown, custom CSS/JS) and the branding images are held **in memory by every
process**, and only the process that served the write reloads them itself.
Without something to carry the change, an admin toggle would take effect on
exactly one replica and the rest would answer with what they booted with — the
admin's own read has a 1/N chance of confirming it, so the symptom is an
intermittently wrong instance rather than an obviously broken one. What carries
it is a counter row: every write bumps it, and every process re-reads it on a
short jittered ticker (~10s) and reloads all three caches when it has moved.
That interval is the staleness bound, it needs no configuration, and it applies
to `VIDRA_ROLE=worker` processes too — they hold the settings overlay and read
it constantly. The one write that does *not* carry is a settings row written
straight into the database by a CLI rather than through the admin API: nothing
bumps the counter, so it lands at the next restart or the next admin save.

### What was actually tested

Two api replicas against one PostgreSQL, verified end to end rather than by
inspection:

| Property | How it was checked |
|---|---|
| Both replicas serve | `GET /healthz` 200 on each replica's port |
| Exactly one leader | one `elected leader` log line; `pg_locks` shows exactly one advisory holder |
| Failover on crash | `SIGKILL` the leader → advisory holders drop to 0, a new leader is elected ~11s later |
| No duplicate work under load | 400 outbox events drained concurrently by both replicas → 406 unique events, 406 deliveries, **0 duplicates** |

The last row is the one that matters, and it was checked against a counterfactual:
with the lease and `SKIP LOCKED` removed and the image rebuilt, the same run
produced **423 deliveries for 406 events — 17 duplicates**. A "no duplicates"
result from a harness that cannot detect duplicates would prove nothing.

Reproduce with `deploy/docker-compose.soak.yml`:

```sh
docker compose -f docker-compose.yml -f deploy/docker-compose.soak.yml \
  --profile core up -d --scale api=2
```

### Caveats, stated plainly

- **This is not a scaling recommendation.** It is evidence that the concurrency
  primitives hold under a real two-process topology. Rolling deploys and load
  balancing are covered above as *correctness* concerns — drain, client IP,
  rate-limit state — but capacity planning and session affinity are not
  covered here.
- **A partitioned leader still holds its lock** until PostgreSQL notices the TCP
  session is gone (`tcp_keepalives_*`, minutes by default). During that window the
  singleton sweeps do not run anywhere. That is the correct failure to have —
  pausing periodic maintenance is safe in a way that running media GC from two
  instances is not.
- **Local media storage does not scale out.** `STORAGE_BACKEND=local` writes to a
  volume only one host can see; multi-instance requires `STORAGE_BACKEND=s3`.
- **Live does not scale out at all**, on any storage backend. See below.
- **The soak ran without an object store or a real search service.** Transcode
  throughput across instances has not been measured under load.

### The live plane is single-host

Everything above is about the api replicas. **Live streaming is not covered by any
of it, and it is single-host by construction.** This is a supported-topology
statement, not a defect list — read it before planning a multi-node deployment
that includes live.

**Live segments never enter the media store.** While a broadcast is running, the
RTMP media server (nginx-rtmp) writes the HLS playlist and its MPEG-TS segments
straight onto a **local Docker volume** (`LIVE_HLS_ROOT`, the `live_hls` volume in
`docker-compose.yml`), and the api serves them by opening the file. They are never
uploaded to `STORAGE_BACKEND`, they have no storage key, and they exist for a
window of about twelve seconds before being deleted. The media server also
**reuses segment names** — the segment called `<id>-0.ts` in this broadcast is a
different segment from the `<id>-0.ts` of the last one.

Three consequences follow, and none of them are configurable:

- **A second api instance cannot serve live.** An api replica on another host sees
  an empty `LIVE_HLS_ROOT`, so every live request it receives is a 404 — and a
  404 that is *indistinguishable* from "no such stream" or "not currently live",
  because live 404s deliberately do not leak which. If you run more than one api
  instance, either keep all of them on the host holding the live volume, or route
  `/api/v1/live/{id}/hls/*` to that host. There is no error message that will tell
  you that you got this wrong; you will see a live stream that never starts.
- **There is no CDN, presigned or IPFS path for live.** The whole delivery
  abstraction (`Direct delivery`, the IPFS mirror, and any CDN configured later)
  operates on stored objects addressed by a storage key. Live bytes have no key,
  no immutable version and no durable copy to point a cache at, so they are always
  served by the api itself, from the origin. A CDN in front of Vidra must not be
  configured to cache `/api/v1/live/…` — the playlist changes every couple of
  seconds and the segment names repeat across broadcasts, which is the exact shape
  of a cache that serves the wrong video. The responses are marked
  `private, max-age=0, must-revalidate` (or `private, no-store` when they carry a
  credential) to say so.
- **Recordings are different.** None of this applies to a replay: when
  `replay_enabled` is set, the finished broadcast is transcoded into an ordinary
  video, and from that point on it is a stored object like any other, with every
  delivery path available to it.

Fixing this properly means replacing the media server's HLS muxer with a
repackager inside Vidra that writes segments through the storage backend. That is
a rewrite of the live plane, it is not planned, and no amount of delivery or
storage configuration substitutes for it.

### The supported publisher profile: 720p30 H.264 + AAC-LC, passed through

**The ingest transcodes nothing.** Whatever the encoder pushes is what every
viewer receives, on one bitrate, with no quality ladder: `master.m3u8` for a live
stream contains zero `EXT-X-STREAM-INF` lines — it *is* the media playlist. A
creator pushing 4K has not made the stream better for anyone with the bandwidth
for it; they have made it unplayable for everyone without.

So the profile to publish, and the one the Studio's "Go live" form states:

| | |
| --- | --- |
| Video | H.264, **1280x720**, **30 fps** |
| Audio | **AAC-LC**, 48 kHz |
| Container | FLV over RTMP |

Anything a browser can decode will *work* — nothing rejects a different profile —
but nothing adapts it either. Live ABR is tracked separately (SCP-05); until it
lands, the ladder for live is whatever the streamer's encoder emits.

### Ending a broadcast, and what it takes to reach the publisher

`POST /api/v1/admin/live/{id}/terminate` (admin or moderator) and `POST
/api/v1/live/{id}/end` (the stream's owner) end a broadcast. They run the same
four steps:

1. **The session ends.** Live HLS 404s immediately, the stream leaves every
   listing, and every playback token outstanding against it dies with it.
2. **The stream key is rotated.** The RTMP boundary authenticates a KEY, not a
   session — without this the publisher's encoder simply reconnects.
3. **The publisher is disconnected**, through the media server's control module.
4. **The recording is finalised into the replay** by the ordinary disconnect
   path, because the recording is still open while the publisher holds the
   socket.

Step 3 is the one with a prerequisite. It needs **`LIVE_INGEST_CONTROL_URL`** —
the base URL of the ingest's HTTP control surface (`http://rtmp:8082` for the
bundled `media` profile), authenticated with the same `LIVE_INGEST_SECRET` the
hooks use. The api refuses to boot with a control URL and no secret: anything
that can reach an unauthenticated control surface can disconnect every publisher
on the instance.

Without it, ending a broadcast still takes it off the air and still kills the
credential — **but the publisher's RTMP socket stays open**, and they keep
uploading segments and a recording to this server's disk until they stop on their
own. The API response says so in its `detail` field rather than reporting a clean
success.

`publisher_disconnected: true` means the media server reported closing at least
one publisher connection, and nothing weaker. A drop that matches nothing answers
`200` with a body of `0` on the bundled ingest — not the `404` the contract first
assumed — so a session that was never really publishing, or one whose publisher
had already gone, is reported as **not** disconnected with a `detail` saying so.
The count the ingest returned rides the audit row's `count` metadata.

The `live_max_duration_secs` watchdog runs **the same four steps**. It used to do
step 1 alone: the state flipped, the playlist 404'd, and the publisher kept
ingesting — "force-closed" named something that had not happened to the only
party uploading bytes. It now rotates the key and drops the publisher as well,
which is also why an over-limit creator must copy a fresh stream key from the
Studio before going live again: without the rotation the encoder reconnects
within seconds and the next sweep cuts it again. What it does **not** do is write
the creator-facing termination reason — a duration cut is the instance's policy,
not a person's decision, and the row's termination columns are the moderator's
and the creator's. It is audited as `content.live.force_close` with the stream in
`resource_id` and `max_duration` as its reason.

`/admin/system` and `/readyz` carry a **`live_ingest`** component:
`not_configured` with no `LIVE_RTMP_URL` (an install that does no live is not a
broken one), `not_configured` *with an explanation* when live is configured and
the control URL is not (an instance that cannot probe its ingest must not report
`ok` for it), `ok` when the ingest's stat page answers, and `down` when it does
not. A dead ingest reads **degraded** in the readiness body with a **200**: only
PostgreSQL takes an api out of rotation, and one shared ingest must never be able
to empty every replica out at once.

### Session recordings — `LIVE_RECORDING_RETENTION`

The media server records every session to `<LIVE_HLS_ROOT>/rec/<id>-<unix>.flv`,
whether or not the stream has replay enabled. That volume is **not covered by the
media backup** (see *Media backup* above), and before this key nothing ever
deleted the files.

| `LIVE_RECORDING_RETENTION` | What happens |
| --- | --- |
| `0` (default) | The recording is deleted as soon as its replay VOD is published. The replay is then the copy — which is what the recording was an intermediate for. |
| a duration, e.g. `168h` | Nothing is deleted on publish. The retention worker (hourly, leader-elected, beside the QoE and audit prunes) deletes recordings older than the window, 200 per pass, oldest first. |

The window is also editable at runtime as the `live_recording_retention_hours`
setting (0 to 8760 hours; default is `LIVE_RECORDING_RETENTION` rounded up to
whole hours), read on every sweep with no restart. **It deletes files.**
Lowering it, or raising it from `0`, makes the next hourly sweep delete every
recording older than the new window, including the only copy of a failed or
replay-disabled broadcast. Setting it to `0` stops the sweep and deletes
nothing already on disk; only recordings whose replay publishes from then on are
removed.

Two things about the default you should know before leaving it there:

- **A failed replay keeps its recording, always.** It is the only copy of that
  broadcast. The failure log says so and names the retention window, so an
  operator reading it knows how long they have to re-transcode.
- **A replay-DISABLED stream's recordings accumulate.** The media server records
  them, no replay is ever published, and so nothing triggers the delete-on-publish
  path. If you run replay-disabled live streams, set a non-zero retention or the
  volume grows without bound.

The sweep never touches `<LIVE_HLS_ROOT>/rec/.keep`. That file is load-bearing:
`record_path` sits inside `hls_path`, and nginx-rtmp's HLS cleanup `rmdir()`s
empty subdirectories of it — which is why replay-to-VOD had never once run on any
deployment before the directory was planted with a `.keep`.

### Concurrent viewers

A live stream's `viewer_count` is the number of distinct viewers who fetched its
HLS **playlist** in the last 90 seconds — the only request in the live path that
means "someone is still watching right now". Viewers are deduped by a keyed,
day-scoped digest held in Redis with a TTL, never persisted and never read back
as anything but a count. The number is refreshed at most every 10 seconds.

**No Redis, no count**: the field is *omitted* rather than reported as zero,
because "nobody is watching" and "this instance cannot tell" are different
statements and only one of them should reach a creator mid-broadcast.

## Splitting the api and the workers

A default install runs one process that does everything: it serves HTTP *and* runs
every background worker. That is `VIDRA_ROLE=all`, and nothing below is required to
run Vidra.

The reason to split is **ffmpeg**. Transcoding runs inside the api process, so in
the single-container topology a busy transcode queue competes with request handling
for the same CPU and memory, and the only way to give the transcoder more headroom
is to give the HTTP server more too. `VIDRA_ROLE` separates the two halves of the
same binary — same image, same configuration — so each can be sized and scaled for
what it actually does:

| `VIDRA_ROLE` | HTTP listener | Background workers |
|---|---|---|
| `all` (default) | yes | yes |
| `api` | yes | **no** |
| `worker` | **no** | yes |

An unrecognised value refuses to boot. The failure it prevents is the quiet one: an
install where nothing transcodes, imports, mirrors or sweeps, whose only symptom is
a queue depth that grows forever.

### Doing it with Compose

```sh
# Add workers beside a full api (the api still runs workers too).
docker compose --profile core --profile worker up -d --scale worker=3

# The real split: the api serves only, the workers do all the background work.
API_ROLE=api docker compose --profile core --profile worker up -d --scale worker=3
```

`worker` layers onto `core`; it is not a stack of its own. The worker service is the
api service with one variable changed — it merges the same `x-api-env` anchor, so a
new configuration key reaches both halves without anyone remembering to copy it.

**If you set `API_ROLE=api`, you must run at least one worker.** There is no
interlock for this and there deliberately is not one: a process cannot tell whether
some other container is draining the queues.

### Local storage stops working the moment the split crosses machines

`STORAGE_BACKEND=local` writes media to a filesystem. On the stock stack that is
fine and it is what you get by default: the `api` and `worker` containers are
different processes on the *same host* sharing the `media_data` volume, so a
rendition the worker writes is a file the api can open.

Put the worker on a **different machine** and the same configuration is silently
wrong. The transcode succeeds, the rendition lands on a disk no api instance can
read, and every playback request for it is a 404 — with nothing in any log to say
why, because from each process's point of view nothing failed. **A multi-machine
fleet requires `STORAGE_BACKEND=s3`**, which is the same requirement multiple api
instances have (see [the multi-instance caveats](#caveats-stated-plainly)).

A worker booting with `VIDRA_ROLE=worker` and `STORAGE_BACKEND=local` logs one
loud warning saying so. It is a **warning and not a refusal** on purpose: refusing
would break the default single-host install, which is a legitimate use of exactly
this configuration, and no process can tell from the inside whether the filesystem
it is writing to is the same one another container is reading.

### Sizing

With the split on, the api container's envelope can shrink — it is serving JSON and
streaming bytes, not encoding video. In the production overlay that is `API_CPUS` /
`API_MEM_LIMIT`; give the freed capacity to the workers (`WORKER_CPUS` /
`WORKER_MEM_LIMIT`) and budget roughly **4× `UPLOAD_MAX_SIZE` of scratch per
concurrent transcode** on the worker's `TMPDIR` volume.

Scaling workers is safe for the same two reasons running several api instances is
(see [Running more than one api instance](#running-more-than-one-api-instance)):
queue work is leased and claimed with `FOR UPDATE SKIP LOCKED`, and the sweep-only
crons are behind a single advisory lock. `--scale worker=3` is three times the
transcode throughput, not three times the same job.

### The leader-election rule

The singleton-cron elector runs **only in roles that run workers**. An api-only
process does not stand for election at all.

This is not an optimisation. If an api-only process could win the advisory lock, it
would hold it while running zero leader-gated sweeps — media GC, the content-hash
backfill, operational-job retention, the transcode-hold sweep and the rest would
simply stop — and the worker that *can* run them would sit as a follower waiting for
a leader that never yields. The symptom would be nothing at all in the logs.

### Runtime settings reach the workers too

The admin-editable settings overlay is **cached in memory by every process**, and
a worker reads it constantly: `transcoding_enabled` at every job pickup, the
resolution ladder / max fps / thread count at every encode, the import
concurrency, the upload ceiling, transcription, the retention windows. Every
process — worker included — re-reads the invalidation counter on a ~10s ticker
and reloads that cache when an admin has written, so a settings change reaches
the worker fleet within about ten seconds without a restart. The mechanism is
the same one described under
[Behind a load balancer](#behind-a-load-balancer).

The `settings_sync` component on the admin status page reports it, but only for
processes that serve HTTP — a worker has no status page to report on, so a
worker that could not reach the counter at all would show up as an unchanged
setting, not as a red component. If a settings change has visibly taken effect
on the api and the workers are still behaving as they were, restart them and
report it.

### Health checks

**A worker has no HTTP listener, so it has no health endpoint.** The image bakes an
HTTP `HEALTHCHECK`, which a worker can only ever fail; the Compose `worker` service
disables it (`healthcheck: {disable: true}`), and any hand-rolled deployment must do
the same or every worker container will be marked unhealthy and anything waiting on
`service_healthy` will hang. Liveness for a worker is process liveness — let the
supervisor restart it if it exits. `GET /readyz` on the api still reports PostgreSQL
and Redis — though only PostgreSQL 503s it, see
[Observability surfaces](#observability-surfaces-p17) — and queue depth and
stalled-queue age are on `/metrics` (`METRICS_ENABLED=true`), which is where a
worker outage is actually visible.

### Shutdown

A worker exits on `SIGTERM` without draining in-flight jobs, by design. Every claim
is held under a renewed lease, so a job interrupted mid-flight is handed back by the
lease-expiry recovery sweep — running on whichever instance is still up — within one
lease. Nothing has to know which workers were alive.

### Rolling it back

Config-only, no data change: drop `API_ROLE` (or set it to `all`), stop the `worker`
profile, restart. The api is running every worker again on the next boot.

## Migrating from PeerTube (`cmd/peertube-import`)

Findings from a real migration attempt against a live PeerTube instance,
2026-08-23. Read this before planning one.

### The binary ships nowhere

`Dockerfile` builds only `./cmd/api`, and the release assets carry only the
`vidra` CLI, so there is no supported way to obtain the importer. Build it:

```bash
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o peertube-import ./cmd/peertube-import
```

### It needs the source DATABASE, not the source host

The importer reads the source PeerTube **PostgreSQL directly** (`--source-dsn`);
it is not an API client. Media is separate and can come straight from object
storage with `--source-storage=s3`, which matters more than it sounds: on an
instance whose media already lives in S3/B2, **no media ever transits the source
host**, and the only thing needing reach into it is the database. PeerTube binds
Postgres to `127.0.0.1`, so that reach is an SSH tunnel — and a tunnel is all the
access the migration requires.

The target is read from the ordinary server config (`config.Load()` —
`DATABASE_URL`, `STORAGE_*`, `FEDERATION_KEY_KEK`), so the importer runs
wherever the Vidra config lives, usually the new host.

### `--source-dsn` has no secret indirection

Every other secret-bearing entry point in this project accepts `@path`, `-` for
stdin, or an environment variable — `vidra setup` documents exactly that, and the
importer's own `--source-s3-access-key` / `--source-s3-secret-key` honour
`PEERTUBE_SOURCE_S3_*`. `--source-dsn` does not, so a production database
password lands in `argv` where any local user can read it from `ps`. Treat that
as a gap to close, and in the meantime run the import on a host where that
exposure is acceptable.

### The version gate is real, and `--force` is not an agent's decision

`ClassifyVersion` accepts source `migrationVersion` in **[700, 1000]** and
refuses anything outside it:

```
source schema version 1040 is newer than the verified range [700, 1000]
— pass --force only after verifying compatibility
```

The flag's help says *"HUMAN operators only; agents MUST NOT set this"*, and that
is the right boundary: the refusal is a statement about what has been **verified**,
not about what happens to work.

What "verifying compatibility" can reasonably mean, given the importer only reads:

1. **Check every column it references still exists.** Extract the quoted
   identifiers from the importer's SQL and diff them against
   `information_schema.columns` on the source. A removed or renamed column is the
   failure that would break the run loudly. On a 1040 source this came back
   **clean** — no referenced identifier was missing.
2. **Check what the newer schema added that the importer does not read.** This is
   the quieter risk and the one worth the time: the import does not fail, it
   silently carries less than the operator assumes.

Neither check proves semantic equivalence — a column that still exists but now
means something else will pass both.

### What it does not carry across

Deliberate, and documented in the tool: moderation state (video blacklist,
account/server blocklists, abuse reports) and user notification settings and
watch history.

Not deliberate, just unread — measured against a real instance, with that
instance's row counts as an illustration of the scale involved:

| Source table | Rows there | What is lost | Status |
|---|---:|---|---|
| `video.views` | 3,170,672 views | per-video view totals | **carried** (see below) |
| `videoChapter` | 20,500 | chapter markers | **carried** |
| `accountVideoRate` | 18,895 | likes / dislikes | **carried** |
| HLS `videoFile` rows | ~3 per video | the quality ladder's rungs | **carried** in reference mode |
| `plugin` (`categories`) | 1 row | the instance's category taxonomy | **carried** (see below) |
| `actorImage` | 12,883 rows, ~1,362 files | account + channel avatars and banners | **carried** (see below) |
| `storyboard` | 1,564 | regenerated by Vidra, so no real loss | n/a |
| `videoSource` | 623 | original-file provenance records | still unread |

Every one now carried runs as a **pass of its own**, after its parents, keyed
by their own ledger rows — not as extra work inside the video or account import.
That is what lets a re-run **backfill them onto entities an earlier release
already imported**. An instance whose catalogue is already in Vidra gets them by
re-running the importer; nothing has to be re-imported from scratch.

View totals are the one counter here, and they are applied as a **delta**: the
ledger remembers the source total it last applied, and a run applies only the
difference. So a re-run against an unchanged source adds nothing, views Vidra
served between runs are not erased, and a source total of zero is read as "no
data" rather than "withdraw everything". The **per-day** rollup
(`video_view_days`) is deliberately left empty — the source has one lifetime
number and no daily history, and inventing buckets for it would fabricate a
shape of data that was never measured. See `docs/peertube-migration.md` §1.1.

Avatars, banners, **video posters and storyboards** are the odd ones out: they
are read from a mounted `--source-local-root` when there is one and otherwise
**fetched over HTTP from the source instance**, never from its object store. No
PeerTube configuration puts any of them there — `object_storage` covers
streaming playlists, web videos, user exports, originals and captions, full stop
— so they live on the source host's local disk whatever the S3 settings say, and
`--source-storage=s3` cannot see them at all. The importer derives the source's
public origin from its own actors' canonical URLs (no new flag) and fetches
`/lazy-static/{avatars,thumbnails,storyboards}/<filename>`, four connections at
a time, with the bytes content-sniffed before anything is stored. That last part
is not belt-and-braces: `/static/avatars/<name>` answers **200 with the web
app's HTML** rather than a 404, and a fetch that trusted the status code would
give every account a 62 KB HTML "avatar". All four are carried under
`--media-mode=reference` too, because there is no object key to reference;
`--media-mode=none` skips them. An asset the instance already has is never
written over. See `docs/peertube-migration.md` §1.3.

> **If your migrated instance shows a broken image on every card, re-run the
> importer.** A release before this one recorded each poster as an object key in
> the source's bucket, which PeerTube never writes — so `has_thumbnail` said true
> and every `/thumbnail` returned 404. The poster pass repairs those rows in
> place and backfills storyboards onto the same catalogue; nothing needs
> re-importing from scratch.

Run `--dry-run` first: it reports the plan and the conflicts and writes nothing
(and, for the image families, sends not one HTTP request to the source). Its
`entities` map now carries `category_taxonomy`, `view_count`,
`video_original_date`, `chapter`, `rating`, `rendition`, `actor_avatar`,
`actor_banner`, `thumbnail` and `storyboard` alongside the older kinds.
`view_count` counts **videos** whose total would be carried, never views;
`video_original_date` likewise counts **videos** carrying an
`originallyPublishedAt`, and is 0 for a source too old to have that column at
all; `category_taxonomy` is one setting, so it is 0 or 1; and `storyboard` is
legitimately lower than the video count, because PeerTube generates none for a
video shorter than three seconds.

### The category taxonomy comes across with the categories

The importer has always carried each video's numeric `category` id, because
Vidra's built-in list uses PeerTube's ids on purpose. That only works while the
source runs the stock 1–18 list. An instance running
**`peertube-plugin-categories`** does not: it deletes the stock entries and
defines its own at higher ids (the instance measured deletes all eighteen and
adds fourteen at 51–65), so every imported video pointed at an id that validated
against nothing and rendered as no category at all.

The taxonomy is now carried too, into the `instance_custom_categories` setting,
which **replaces** the built-in list when set. It is read from the source's
`plugin` row — settings key `json-categories-as-text`, whose value is a JSON
string that has to be parsed as JSON a second time — and both halves are honoured:
`add` defines the instance's categories, `delete` withdraws stock ids, and what
Vidra ends up offering is what the source offers.

Two rules govern the re-run, because this is one setting an operator also edits
by hand:

- **A source without the plugin gets no override.** Absent, disabled,
  uninstalled, or carrying no taxonomy all read the same way: Vidra's built-in
  list stands and nothing is written. Same when the source's plugin describes
  exactly the built-in list — an override restating it would freeze a shipped
  list against every future change to it.
- **An operator's taxonomy is never clobbered.** The ledger records the exact
  value the import applied (migration 0113). A stored value that still equals it
  is the import's own and is updated when the source moves; anything else — an
  edit, a hand-configured taxonomy that predates the import, a key the operator
  cleared — is left exactly as it is, and the run reports it under `conflicts`
  so the divergence is visible rather than silent. Nothing is ever *removed*
  either: a source that drops its plugin mid-migration leaves the last carried
  taxonomy in place, because the videos already imported still carry its ids.

Run through the **admin API / worker**, the write takes effect immediately (the
server reloads its settings overlay). Run from the **CLI** against a database a
server is already serving, the row is written but that server keeps its cached
overlay until it restarts or an admin saves any instance setting — so restart it,
or expect the new categories to appear at the next boot.

### Instance name, description and terms are NOT in the database

Checked on a live source: they are not there to carry. `application.configPart`
holds only object-storage configuration, and the instance's identity —
`instance.name`, `instance.description`, `instance.terms`, the admin contact —
lives in **`config/local-production.json` on the source host**, which
`--source-dsn` cannot reach by design (the migration only needs the database, and
usually reaches it through an SSH tunnel).

So this stays a **manual step**: copy those values into Vidra's admin settings
after the import. Do not go looking for them in the source database; they are not
in it.

### Reference mode works

Verified end to end against a real instance: `--media-mode=reference` records the
source's object keys, Vidra resolves them against its configured store, and the
bytes stream correctly — master playlist, variant playlist and segments all
served, including `206 Partial Content` for Range requests, which is what a
player needs to seek.

One thing to know before choosing it:

- **The store has to BE the source bucket.** Reference mode records
  bucket-relative keys, so they only resolve if Vidra points at the bucket the
  objects are in. The imported instance is therefore *not* independent of the
  source. Give it a **read-only** credential so it structurally cannot modify
  the origin instance's media, and keep `MEDIA_GC_ENABLED=false` — GC's ownership
  marker will also refuse to sweep an unowned bucket on its own, so the two
  together are defence in depth. **Do not adopt the bucket**; adopting stamps
  ownership and re-enables destructive sweeps against media Vidra has no rows for.
Rendition rows used to be the gap here: the API reported `renditions: []` even
though the imported master carried variants (240p/360p/480p in the case
measured), so the quality menu rendered empty while playback and ABR worked fine
(hls.js reads levels from the manifest, not from the API). They are now carried
in reference mode — one row per rung of the referenced tree, read from the
source's HLS `videoFile` rows. Two notes on what those rows say:

- `key_prefix` points at the source tree's **directory**, which is where the rung's
  variant playlist and segments actually live. PeerTube keeps every rung of a
  ladder side by side in one directory rather than a directory per rung, so all
  of a video's imported rungs share it. There are no progressive per-rung
  download assets under it; the download endpoint already skips a rung whose
  asset is missing, so nothing promises a file that is not there.
- Rung **heights** come from the source. **Widths** come from the source when it
  records them (`videoFile.width`, or `video.aspectRatio` × height); failing
  both, they are derived 16:9, because `video_renditions` CHECKs `width > 0` and
  there is no "unknown" to store. The guess is confined to the width — the
  height, which is what a quality menu labels a rung with, is never guessed.

Note also that **copy mode is not a copy**: it regenerates HLS through Vidra's
transcoding pipeline. On a catalogue of any size that is the dominant cost — 2,039
hours of source on 4 vCPU is months of wall clock, not hours. If independence from
the source bucket is the goal, a server-side object-store copy of the referenced
keys is the cheaper route: it duplicates the media without re-encoding a frame.
