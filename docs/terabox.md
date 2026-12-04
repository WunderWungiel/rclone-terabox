# Terabox backend

Work in progress. The full reference (set-up, options, limitations, the
restic recipe) comes with the finished backend. This page holds the API
notes the backend is built from.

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
