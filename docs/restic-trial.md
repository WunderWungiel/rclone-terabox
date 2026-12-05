# restic over `rclone serve restic`: trial results

Measured with [`scripts/restic-trial.sh`](../scripts/restic-trial.sh)
against a throwaway free account (1 TB, not premium), restic 0.20.0,
rclone v1.76.0 with this backend, default restic pack size (16 MiB) and
connections (5), default backend options. Source data is random
(incompressible): 40 % in files of 4 KiB–1 MiB, the rest in files of
50–500 MiB. `backup2` is an incremental backup after rewriting about 5 %
of the files. `requests` counts every HTTP request the backend made (API,
upload host and download host). `cleanup` is `rclone cleanup` (empties
the trash) and makes no counted requests at `-vv` level.

## 2026-12-04: 1 GiB trial

1 073 741 824 bytes in 817 files.

| phase | seconds | requests | result |
|---|---:|---:|---|
| init | 18 | 31 | ok |
| backup | 271 | 530 | ok, ≈ 3.8 MiB/s |
| backup2 | 69 | 114 | ok |
| snapshots | 15 | 23 | ok |
| restore | 585 | 361 | ok, identical to source, ≈ 1.75 MiB/s |
| forget --prune | 107 | 231 | ok |
| check | 26 | 102 | ok |
| check --read-data-subset=10% | 77 | 120 | ok |
| cleanup | 4 | – | ok |

- Where the requests go: `backup` is 312 chunk uploads (4 MiB each) to
  the upload host, 66 `precreate` + 66 `create` (one pair per pack or
  index file), 71 `filemetas` (rclone checks whether each file exists
  before uploading) and 5 listings. `restore` is 192 ranged GETs on the
  download host and 151 `filemetas` (download links). `check` is mostly
  listings (74).
- Every HTTP answer was 200, 206 or 302 (the download link redirects to
  the file host): no 4xx, no 5xx, no retries, no re-login, no rate limit.
- Downloads are slower than uploads. Terabox throttles free accounts.

## 2026-12-04/05: 50 GiB soak

53 687 091 200 bytes in 40 788 files, ≈ 3 200 packs of 16 MiB. Round 1
runs every phase on a new repository. Rounds 2 and 3 run back to back on
the same repository and source, each after rewriting about 5 % of the
files (≈ 2.4 GiB): `backup`, `forget --keep-last 1 --prune`, `check`,
`check --read-data-subset=10%`, `cleanup`.

This build had neither of the two fixes the soak led to (see below).

### Round 1

| phase | seconds | requests | rclone ERROR lines | result |
|---|---:|---:|---:|---|
| init | 18 | 31 | 0 | ok |
| backup | 12 561 | 24 833 | 0 | ok, **4.1 MiB/s** |
| backup2 | 741 | 1 485 | 2 | ok |
| snapshots | 17 | 23 | 0 | ok |
| restore | 29 045 | 14 366 | 18 | ok, identical to source, **1.8 MiB/s** |
| forget --prune | 128 | 526 | 0 | ok |
| check | 46 | 296 | 0 | ok |
| check --read-data-subset=10% | 2 883 | 1 307 | 0 | ok |
| cleanup | 3 | – | 0 | ok |

### Rounds 2 and 3

| round | backup s | backup req | prune s | prune req | prune ERROR lines | check s | read-data s | result |
|---|---:|---:|---:|---:|---:|---:|---:|---|
| 2 | 327 | 936 | 1 119 | 2 568 | 81 | 47 | 2 868 | ok |
| 3 | 487 | 1 239 | 2 369 | 4 153 | 114 | 46 | 2 904 | ok |

Round 3's prune repacked 314 packs (5.1 GiB, 33 min at upload speed) and
deleted 339 files (6 min).

`rclone about` (used): 0.9 MB before, 56.54 GB after round 1, 56.56 GB
after round 2, 56.57 GB after round 3. After the repository was deleted
to the trash: 16 MiB, so the trash doesn't count against the quota.

### What the ERROR lines were

Every phase still succeeded: restic retried each failed request.

- **Downloads cut short** (restore 18, read-data 1):
  `Didn't finish writing GET request (wrote 4718592/19076677 bytes):
  unexpected EOF`, or `connection reset by peer`. The download host
  dropped the connection mid-body. restic retried the pack and the
  restore was identical to the source. This build left the cut to the
  caller; the backend now resumes such downloads itself (see
  [Downloads](terabox.md#downloads)).
- **Deletes refused as too frequent** (prune 81 and 114): `delete
  "/restic-soak/data/33/…" failed (errno 31034)`. restic retried each
  delete up to 10 times. The 2 in round 1's `backup2` weren't kept (the
  phase log was overwritten by later rounds).

### The delete rate limit and the fixes

`/api/filemanager` answers a refused delete with `errno 12` and the real
reason, `31034` ("The frequency of operation is too soon"), in the item.
The backend didn't look at the item, so it didn't retry. **Fix 1:** an
item's rate-limit or retryable errno now counts as the call's, so the
backend waits and retries.

With fix 1, deleting the repository's 3 232 files with `rclone delete
--checkers 8` showed the limit itself: **exactly 60 deletes a minute**,
whatever the concurrency. 836 calls were refused at least once and 424
ran out of their 10 low-level retries (rclone's high-level retries
finished the job; 56 min). **Fix 2:** the backend spaces filemanager calls
(delete, move, copy, rename) one second apart. Deleting 200 files with 8
checkers then took 3 min 22 s with no errors: 8 calls were refused and
each succeeded on its first retry.
