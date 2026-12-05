---
title: "Terabox"
description: "Rclone docs for Terabox"
---

# Terabox

[Terabox](https://www.terabox.com) is a cloud storage service with 1 TB
for free accounts. This backend is not part of upstream rclone: build
the binary from this repository (see [README.md](../README.md)).

It uses the unofficial web API (the one the website and the desktop
client use), so it is **experimental**: Terabox can change that API
without notice.

Paths look like `remote:path`, e.g. `remote:Backups/2026`.

## At a glance

| | |
|---|---|
| Modification times | yes, 1 s precision (D4) |
| Hashes | `md5` for files up to 4 MiB, and a `terabox` hash for every file (D3) |
| Server-side copy, move, rename, directory move | yes |
| Free space (`rclone about`) | yes |
| Trash | yes: deletes go to the trash, `hard_delete` skips it, `rclone cleanup` empties it (D9) |
| Case-sensitive names | no (D8) |
| Empty files and empty directories | yes (D5) |
| Max file size | 4 GiB on free accounts, 128 GiB on premium (D12) |
| Streaming uploads (unknown size) | no: `rcat` fails, `mount` needs `--vfs-cache-mode writes` |
| Names with emoji (4-byte UTF-8) | no: Terabox refuses them |

Tested against the real service on a free account: the rclone
integration suite and `test_all` pass, a `mount` smoke test passes, and
a 50 GiB restic repository went through backups, a full restore, prunes
and checks (2026-12-04/05, see [restic-trial.md](restic-trial.md)).

## Configuration

```console
rclone config
```

Choose `n` (new remote), give it a name, pick type `terabox`, then enter
the **email** and **password** of your Terabox account. rclone logs in
straight away and stores the session cookie in the remote's config. The
password is stored obscured.

```console
rclone lsd remote:
rclone ls remote:Backups
rclone copy /home/source remote:Backups/source
```

### When the login asks for a CAPTCHA

Terabox sometimes answers a login with a slider CAPTCHA ("verification")
instead of a session. The backend never tries to solve it. You get an
error like:

```text
terabox: cookie rejected: Terabox refused the login (errno 460030 "dragdrop"): it wants a captcha (verification), or it got a wrong email or password. Log in at terabox.com in a browser and run `rclone config update remote cookie <ndus value>`, or run `rclone config reconnect remote:` again later
```

Terabox gives the same answer for a wrong password and for a CAPTCHA, so
the message names both (D15). Check the password first. Then:

1. Log in at <https://www.terabox.com> in a browser.
2. Open the developer tools (F12), then **Application** (Chrome) or
   **Storage** (Firefox) → **Cookies** → `https://www.terabox.com`.
3. Copy the value of the cookie named **`ndus`**.
4. Store it:

   ```console
   rclone config update remote cookie <ndus value>
   ```

   The whole `Cookie:` header (`ndus=…; lang=en; …`) works too.

The cookie is valid for about a year (D14). You can also leave email and
password empty and use only a cookie; the backend then can't log in
again by itself when the cookie expires.

**Logins are rate-limited by Terabox.** A failed login can put the
account into "verification" for hours, during which every login,
even with the right password, asks for a CAPTCHA. That's why the backend
reuses the stored cookie and logs in at most once every 10 minutes.
The cookie route above works during that time.

### Signing in again, and Backrest notifications

When Terabox rejects the cookie mid-run, the backend:

1. Re-reads `cookie` from the config. If it changed (you ran
   `rclone config update`, or another rclone process logged in), it uses
   the new one. A running `rclone serve restic` picks it up with no
   restart.
2. Otherwise, if email and password are set, logs in once (at most once
   every 10 minutes, shared by all transfers), saves the new cookie in
   the config and retries.
3. If that isn't possible (no credentials, a CAPTCHA, a login less than
   10 minutes ago), it stops with a fatal error that isn't retried:

   ```text
   terabox: cookie rejected: Terabox needs you to sign in again: run `rclone config reconnect remote:`, or log in at terabox.com in a browser and run `rclone config update remote cookie <ndus value>`
   ```

If Backrest reports a failed backup with **`terabox: cookie rejected`**,
the stored session is gone and the automatic login didn't work. Run one
of the two commands from the message (as the user Backrest runs as, or
with `docker exec` inside its container). The next backup will work;
nothing in the repository is lost.

## How it behaves

### Hashes and modification times

Terabox lists each file's MD5, but for files over 4 MiB it is the MD5 of
the JSON list of the MD5s of each 4 MiB block, not of the content (D3).
So the backend offers:

- **`md5`**: the real MD5, for files up to 4 MiB. Larger files have no
  `md5` (empty), so `rclone check` falls back to size for them unless you
  use `--download`.
- **`terabox`**: the block-list hash, for every file. rclone can compute
  it for any file, so `rclone hashsum terabox /local/dir` and
  `rclone hashsum terabox remote:dir` can be compared, and
  `rclone hashsum terabox --download remote:dir` checks the stored
  content against it.

Files uploaded through the website follow the same rule. Files uploaded
with the desktop app weren't checked.

Modification times are stored at upload (`local_mtime`) and read back
with 1 s precision (D4). They can't be changed without re-uploading.

### Uploads

Files are uploaded in 4 MiB chunks, `upload_concurrency` (default 4) of
them at a time per file, so memory use is about 16 MiB per transfer. Each
chunk's MD5 is checked against the server's answer. The file only
appears once every chunk is stored: a failed or cancelled upload leaves
nothing behind.

Replacing a file overwrites it in place (D6). Copying or moving onto an
existing file deletes the target first (D11).

The size must be known in advance, so uploads of unknown size (`rcat`,
writes through `mount` without a VFS cache) fail with
`can't upload files of unknown size`. Use `--vfs-cache-mode writes` (or
`full`) with `mount` and `serve`.

### Downloads

The download host sometimes drops the connection in the middle of a
file (about once per 3 GiB in testing). The backend then asks for the
rest of the file from the byte where it stopped, with a new download
link if the old one is refused, so the reader (restic, `mount`, `serve`)
sees no error. It gives up after `--low-level-retries` (default 10) cuts
in a row that delivered no data.

### Deletes and the trash

Deleted files and folders go to the Terabox trash (D9). The trash
doesn't count against the quota: after 56 GB of restic packs were deleted
to the trash, `rclone about` showed 16 MiB used.

- `hard_delete = true` (`--terabox-hard-delete`) removes just the deleted
  items from the trash too.
- `rclone cleanup remote:` empties the **whole** trash of the account,
  including things deleted on the website.

### File names

Names are case-insensitive: `File.txt` and `file.txt` are the same file
(D8). These characters are replaced by look-alikes from the Unicode
full-width range (see [encoding](https://rclone.org/overview/#encoding)):
`\ / : * ? " < > |`, control characters, DEL, invalid UTF-8, a trailing
space and a trailing `.`, as found by `rclone test info`.

Terabox can't store:

- **emoji** and other characters outside the Basic Multilingual Plane
  (4 bytes in UTF-8): you get `Invalid file name (errno -7)`.
- a **trailing no-break space** (U+00A0): Terabox strips it, so the file
  is stored under a different name.
- **long names**: a name of 986 ASCII characters was accepted (or 493
  two-byte, 328 three-byte characters).

### Free space

`rclone about` reports the quota (1 TiB on a free account), the space
used, and free = total − used. New free accounts get most of that 1 TB
for a limited time on top of a permanent base; Terabox itself reports
30 GiB as "free" on such an account. If the bonus expires, the real free
space drops.

### Regional hosts

Some accounts live on a regional API host. The backend follows Terabox's
redirect and stores the host in the remote's `base_url`; you don't need
to set it.

### Limitations

- **Unofficial API**: it can change or be blocked without notice.
- **No CAPTCHA solving**: a login that asks for one needs the browser
  cookie (see above).
- **4 GiB file limit** on free accounts (larger uploads fail with
  errno 58 before any data is sent).
- **No streaming uploads**, so no `rcat`, and `mount`/`serve` need a VFS
  cache for writes.
- **No emoji in names**, and a trailing no-break space is lost.
- **`md5` only up to 4 MiB**; use the `terabox` hash or `--download` for
  larger files.
- **Deletes go to the trash** unless `hard_delete` is set; `rclone
  cleanup` empties the whole trash.
- **About one delete, move, copy or rename per second** per account:
  Terabox refuses faster ones, so the backend spaces them. Deleting
  thousands of files takes about a minute per 60 files.
- No public links, no shared folders, no metadata, no recursive listing
  in one call (`ListR`).

## Using with restic and Backrest

[restic](https://restic.net) can keep its repository on Terabox through
`rclone serve restic`, and [Backrest](https://github.com/garethgeorge/backrest),
a web UI for restic, works the same way. Tested with restic 0.20.0.

### Setup

1. **Point restic at this binary**, since a stock rclone has no
   `terabox` backend:

   ```console
   restic -r rclone:remote:restic \
     -o rclone.program=/path/to/this/rclone \
     init
   ```

2. **In Backrest**, set the repository URI to `rclone:remote:restic` and
   add the flag:

   ```text
   -o rclone.program=/path/to/this/rclone
   ```

   The rclone config must be readable **and writable** by the user
   Backrest runs as: the backend saves the new cookie there after an
   automatic login. In the Docker image, mount the config directory at
   `/root/.config/rclone` (not read-only) and mount the binary (built
   with `CGO_ENABLED=0`).

### Recommendations

- **The trash fills up with old packs.** `restic prune` deletes packs to
  the Terabox trash. It didn't count against the quota in testing, so
  emptying it is optional: `rclone cleanup remote:` empties the whole
  trash of the account. Don't set `hard_delete` for restic: it doubles
  the API calls of every delete.
- **Keep the password outside the backup** and use a strong one: anyone
  who can download the repository can try passwords offline.
- **Keep the stored cookie.** Don't delete the `cookie` line from the
  config: every new login risks a CAPTCHA.
- **Mind the 1 TB.** restic needs room for prune to repack; keep some
  margin, and remember the free-account bonus may expire.

### Expected speed

On a free account, measured with a 50 GiB repository (see
[restic-trial.md](restic-trial.md)):

| | speed | 300 GB would take |
|---|---:|---:|
| first backup | 4.1 MiB/s | ≈ 19.5 h |
| restore | 1.8 MiB/s | ≈ 45 h |
| `check` of 50 GiB (≈ 3 200 packs) | 46 s | |
| `check --read-data-subset=10%` of 50 GiB | 48 min | |

Downloads are slower than uploads: Terabox throttles free accounts. Later
backups only upload changed data. `prune` re-uploads the packs it
repacks at upload speed, and deletes about one pack per second.

## Options

### Standard options

Here are the Standard options specific to terabox (Terabox).

#### --terabox-email

Terabox account email.

Used to log in, and to log in again automatically when the session expires.
Leave empty to use only a browser cookie (see cookie).

Properties:

- Config:      email
- Env Var:     RCLONE_TERABOX_EMAIL
- Type:        string
- Required:    false

#### --terabox-password

Terabox account password.

**NB** Input to this must be obscured - see [rclone obscure](/commands/rclone_obscure/).

Properties:

- Config:      password
- Env Var:     RCLONE_TERABOX_PASSWORD
- Type:        string
- Required:    false

### Advanced options

Here are the Advanced options specific to terabox (Terabox).

#### --terabox-cookie

Session cookie.

Set automatically after each login, so you normally leave it alone.

If logging in asks for a CAPTCHA, log in at terabox.com in a browser and
paste either the whole cookie string or only the value of the ndus
cookie here.

Properties:

- Config:      cookie
- Env Var:     RCLONE_TERABOX_COOKIE
- Type:        string
- Required:    false

#### --terabox-domain

Terabox web domain to start from.

Don't change it without a reason.

Properties:

- Config:      domain
- Env Var:     RCLONE_TERABOX_DOMAIN
- Type:        string
- Default:     "https://www.terabox.com"

#### --terabox-base-url

Regional API host of the account.

Set automatically when Terabox redirects the account to another host.

Properties:

- Config:      base_url
- Env Var:     RCLONE_TERABOX_BASE_URL
- Type:        string
- Required:    false

#### --terabox-user-agent

User-Agent sent to the Terabox web API.

Properties:

- Config:      user_agent
- Env Var:     RCLONE_TERABOX_USER_AGENT
- Type:        string
- Default:     "terabox;1.42.2.150;PC;PC-Windows;10.0.22631;WindowsTeraBox"

#### --terabox-upload-concurrency

Number of chunks of one file uploaded in parallel.

Memory use is upload_concurrency × 4 MiB per transfer.

Properties:

- Config:      upload_concurrency
- Env Var:     RCLONE_TERABOX_UPLOAD_CONCURRENCY
- Type:        int
- Default:     4

#### --terabox-hard-delete

Delete files permanently instead of moving them to the trash.

Only the deleted items are removed from the trash; the rest of it is
left alone (rclone cleanup empties it).

Properties:

- Config:      hard_delete
- Env Var:     RCLONE_TERABOX_HARD_DELETE
- Type:        bool
- Default:     false

#### --terabox-encoding

The encoding for the backend.

See the [encoding section in the overview](/overview/#encoding) for more info.

Properties:

- Config:      encoding
- Env Var:     RCLONE_TERABOX_ENCODING
- Type:        Encoding
- Default:     Slash,LtGt,DoubleQuote,Colon,Question,Asterisk,Pipe,BackSlash,CrLf,Del,Ctl,LeftCrLfHtVt,RightSpace,RightPeriod,RightCrLfHtVt,InvalidUtf8,Dot

#### --terabox-description

Description of the remote.

Properties:

- Config:      description
- Env Var:     RCLONE_TERABOX_DESCRIPTION
- Type:        string
- Required:    false

## Development and testing

Unit tests run against a fake server:

```console
go build ./... && go vet ./... && go test -race ./...
```

The integration suite needs a **throwaway** account, configured as a
remote called `TestTerabox`:

```console
go test ./backend/terabox -remote TestTerabox: -v -timeout 90m
```

Without `-remote` it is skipped; with a remote that isn't configured it
fails. The other checks run on 2026-12-04:

```console
# rclone's test runner (only the backend suite can run out of tree,
# see fstest/test_all/config.yaml)
go run github.com/rclone/rclone/fstest/test_all -backends terabox

# which characters need encoding (results in info.json)
./rclone test info --all --terabox-encoding None --write-json info.json TestTerabox:info-probe

# mount smoke test
./rclone mount TestTerabox:scratch /tmp/mnt --vfs-cache-mode writes &
cp ten.bin /tmp/mnt/ && ls -l /tmp/mnt           # size 10485760
mv /tmp/mnt/ten.bin /tmp/mnt/moved.bin
cat /tmp/mnt/moved.bin | md5sum                  # matches the source
rm /tmp/mnt/moved.bin && fusermount -u /tmp/mnt
```

The restic trial script is [`scripts/restic-trial.sh`](../scripts/restic-trial.sh);
results are in [restic-trial.md](restic-trial.md).

## API notes

Recorded on 2026-12-04 by `cmd/terabox-probe` against a throwaway free
account (1 TB, not premium) on `https://www.terabox.com`. The raw answers
are in `testdata-raw/` (gitignored). Sanitised copies of the ones the
tests use are in `backend/terabox/testdata/`. Re-run the probe with:

```console
go run ./cmd/terabox-probe -remote TestTerabox [-webfile /path] [-slow] [-q 1,3,15]
```

It reads `cookie`, `email` and `password` of the remote from
`rclone.conf`, never writes the config, and works inside a
`/rclone-probe-<unix>` folder that it deletes (to the trash) at the end.
Question 15 makes up to 2 login calls per run: don't repeat it within a
few minutes (see D15).

### Common request shape

- Every API call carries `app_id=250528`, `channel=dubox`, `clienttype=0`
  and, where needed, `jsToken` as query parameters, plus the headers
  `Cookie`, `Referer`, `X-Requested-With: XMLHttpRequest` and the
  `User-Agent` of the desktop client.
- Every JSON answer has `errno` (a few `error_code`, e.g. download
  hosts). The HTTP status is 200 even for errors, except on download
  hosts (403).
- The jsToken is in the home page (`GET /`) between `fn%28%22` and
  `%22%29` (128 characters).
- `/api/create` and `/api/precreate` take `multipart/form-data` bodies;
  `/api/filemanager` takes `filelist=<json>` urlencoded.
- `GET /rest/2.0/pcs/file?method=locateupload` gives the upload host
  (`c-jp.terabox.com` here, `expire` 600 s). Chunks go to
  `https://<host>/rest/2.0/pcs/superfile2?method=upload&...` as a
  multipart field `file`; the answer is `{"md5": "<chunk md5>"}` with
  `Content-Type: text/html`.
- `/api/create` answers with `size: 0` and an obfuscated `md5` (see D3):
  don't take the size from it.
- `/api/quota` on this new account: `total` 1 TiB, `free` exactly
  30 GiB. `free` is not `total - used`. It is most likely the permanent
  base quota: new accounts get about 994 GB on top for a limited time
  (older accounts have a permanent 1 TB). The backend reports free space
  as `total - used` (what can be stored now), and the docs warn that the
  temporary part can expire.
- `/rest/2.0/membership/proxy/user?method=query` gives `is_vip`.
- Async `filemanager` operations (copy, `async=2`) answer with a
  `taskid`. `/share/taskquery?taskid=` answers `status` `running` /
  `success` / `failed`, `task_errno`, and per item `error_code` (`-8`
  when the target exists).
- Synchronous `filemanager` errors come as top-level `errno` 12 with the
  per-item reason in `info[].errno`.

### Decisions

Each row answers the spec's probe question with the same number and
names the branch the backend takes. Later plan tasks implement the named
branch.

| # | Observed | Branch taken |
|---|---|---|
| D1 | A garbage `ndus` and an empty cookie both give HTTP 200 with `errno -6` on `/api/check/login`, `/api/list` and `/api/precreate` (`errmsg "user not login"`), **without** a `Url-Domain-Prefix` header. This account lives on `www` (the login answer's `url_domain_prefix` is `www`), so a "moved" answer could not be produced. | Bad cookie = errno `-6` without `Url-Domain-Prefix`, plus `104` (reference, not seen). `-6` **with** the header = base URL moved (reference behaviour, kept, not seen). |
| D2 | `/api/list`, `/api/check/login` and directory create work without a jsToken, and `/api/list` ignores a mangled one. `/api/precreate` without one gives `4000023` ("need verify"). `/api/filemanager` without one, or with a mangled one, gives `450016` ("need verify"). | Stale/missing jsToken = errno `4000023` or `450016`: refetch once, retry once. |
| D3 | `/api/list` and `/api/filemetas` return plain hex `md5`. For 1 B, 4 MiB−1 and 4 MiB it is the content MD5. For 4 MiB+1 and 20 MiB it is `md5(json(4 MiB block MD5s))` (`["a","b"]`, no spaces). A 11.5 MB mp3 uploaded through the **web UI** matches the same 4 MiB block rule. The desktop app was not checked. `/api/create` and `/api/recycle/list` return the obfuscated form; `DecodeMD5` gives the same values. | **Rule 1 + 2**: `hash.MD5` only for size ≤ 4 MiB (`""` above), plus a custom `terabox` hash (4 MiB block-list MD5) for every file. Decode any md5 that isn't plain hex. Desktop-app uploads unverified: documented. |
| D4 | `local_mtime` sent at precreate/create (1600000000) comes back unchanged in `/api/list` and `/api/filemetas`. | Modtimes supported, precision 1 s, read from `local_mtime`, sent at upload. |
| D5 | precreate + create with `block_list []` → errno 2 ("param err"). With `["d41d8cd98f00b204e9800998ecf8427e"]` and no chunk upload → a 0-byte file (uploading one empty chunk works too). | Empty files supported: precreate + create with the empty-content MD5 as the only block, no chunk upload. |
| D6 | `create` with `rtype=3` over an existing file: errno 0, a **new** `fs_id`, the new content is served, no duplicate name in the folder. | `Update` uses `rtype=3`. |
| D7 | Download links from `filemetas?dlink=1` and from `/api/download` (with `sign`) both honour `Range` (206 + `Content-Range`). Without the cookie: 403, `error_code 31045` ("user not exists"). A tampered `sign`: 403, `error_code 31362` ("sign error"). The same dlink still serves a ranged read (206, right bytes) after 20 minutes; real expiry not reached. | Send the cookie on dlink GETs. A 403 (or other 4xx) on a cached/fetched dlink → refetch the link once, then fail. |
| D8 | Case-insensitive: after creating `Case.txt`, stat `case.txt` finds it and creating `case.txt` fails with `-8`. `? : * " < > \|` → `-7` (invalid name). `\` is a path separator (`a\b.txt` created folder `a` with `b.txt`). A trailing space and a trailing `.` are stripped. A leading space, `+ & % # …` and `ü ñ ï` are kept as sent. | `CaseInsensitive: true`. The encoder must cover `\ ? : * " < > \|`, right space and right period (the reference set does). Firmed up by `rclone test info` (Task 9). |
| D9 | `filemanager?opera=delete` moves to the trash (the `fs_id` shows in `/api/recycle/list`). `POST /api/recycle/delete` with `fidlist=[<fs_id>]` removes just that item from the trash (errno 0, gone from the list). | `hard_delete` option exists: delete, then `recycle/delete` of the deleted ids. `recycle/clear` only in `CleanUp`. |
| D10 | precreate accepts the placeholder block list (1 or 2 fake MD5s) for every size, and the real list too; create with the real list succeeds either way. precreate's returned `block_list` only echoes the placeholder count (`[0,1]` for 5 chunks), so it is ignored and every chunk is sent. | **Stream**: placeholder list at precreate, real list at create. No spooling. |
| D11 | `filemanager?opera=move` with `ondup=overwrite` onto an existing file: errno 12, `info[0].errno -8`; nothing moved, the target keeps its content. A copy onto an existing file with `ondup=fail` fails in the task with `error_code -8`. | Not used for `Update` (D6 covers it). Move/Copy onto an existing target must remove the target first (or treat `-8` as "exists"); Task 8 decides. |
| D12 | On the free account a precreate claiming 1100 blocks (4.3 GiB) fails with errno 58 ("upload single file vip limit"): the 4 GB size limit comes first. No block-count limit seen. | 4 MiB chunks for every account; no premium chunk table. Premium paths stay fake-tested only. |
| D13 | 200 `/api/list` calls, 16 in flight, in 6 s: all HTTP 200, errno 0. No rate limiting seen. | Keep the spec's list unverified: retry HTTP 408/429/500/502/503/504/509 and errno 31034, 31080, 36001, 36012, 36031, 9001; rate limit = 31034 and HTTP 429. |
| D14 | No API answer (check/login, list, filemetas, precreate, upload, create, filemanager, download) carries a `Set-Cookie`. Login sets `ndus` with `Max-Age` 31536000 (1 year), domain `.terabox.com`. The old `ndus` keeps working after a new login. | No keep-alive capture needed. The stored cookie lasts about a year; re-login covers the rest. |
| D15 | Login (`GET /wap/outlogin/login` → `pcftoken` in `templateData`; `POST /passport/prelogin` → `seval`, `random`, `timestamp`; `GET /passport/getpubkey` → AES-encrypted **PKCS#1** RSA key; `POST /passport/login`) succeeds on the first try **without a CAPTCHA**: `{"code":0,...}` and `Set-Cookie: ndus`. A wrong password 30 s later → `{"errno":460030,"errmsg":"dragdrop"}` (slider verification). The right password 30 s after that → `{"errno":424629,"errmsg":"need verify"}`. No distinct "wrong password" answer was seen: Terabox asks for verification instead. | Password login works and is implemented. Any `/passport/login` answer without `code 0` + `ndus` is fatal `ErrBadCookie`. `460030` and `424629` (and anything with `verify`/`captcha`/`dragdrop`) → "captcha required". A wrong password can't be told apart from a CAPTCHA, so the message names both causes. Logins stay rare (stored cookie, ≥10 min apart) because one failed login puts the account into verification. |
