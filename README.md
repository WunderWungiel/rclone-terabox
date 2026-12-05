# rclone-terabox

An [rclone](https://rclone.org) backend for [Terabox](https://www.terabox.com),
built as a custom rclone binary (rclone v1.76.0 plus `terabox`).

It talks to the unofficial Terabox web API, so treat it as
**experimental**: Terabox can change that API at any time. It is tested
against the real service, including the rclone integration suite and
restic soak tests (see [docs/restic-trial.md](docs/restic-trial.md)).

Full reference: [docs/terabox.md](docs/terabox.md).

## Build

```console
go build -o rclone .
```

The result is a complete rclone with every stock backend plus `terabox`.

For Docker images based on Alpine (such as Backrest), build a static
binary, and set `GOARCH` if the target isn't x86_64:

```console
CGO_ENABLED=0 go build -o rclone-terabox .
```

## Set up a remote

```console
./rclone config
```

Choose `n` (new remote), name it (e.g. `terabox`), pick type `terabox`,
then enter your account's **email** and **password**. rclone logs in and
stores the session cookie in the config. Check it works:

```console
./rclone lsd terabox:
./rclone about terabox:
```

If the login asks for a CAPTCHA (or the password is wrong: Terabox
answers both the same way), log in at terabox.com in a browser, copy the
value of the `ndus` cookie (developer tools → Application/Storage →
Cookies) and run:

```console
./rclone config update terabox cookie <ndus value>
```

Details in [When the login asks for a CAPTCHA](docs/terabox.md#when-the-login-asks-for-a-captcha).

## Everyday use

```console
./rclone ls terabox:Backups
./rclone copy ~/photos terabox:Photos
./rclone sync ~/docs terabox:Docs
./rclone mount terabox: /mnt/terabox --vfs-cache-mode writes
```

## Backups with restic or Backrest

restic stores its repository on Terabox through `rclone serve restic`.

1. Point restic at this binary:

   ```console
   restic -r rclone:terabox:restic \
     -o rclone.program=/usr/local/bin/rclone-terabox \
     init
   ```

   In **Backrest**, use the URI `rclone:terabox:restic` and add this
   flag to the repository:

   ```text
   -o rclone.program=/usr/local/bin/rclone-terabox
   ```

2. In Docker, mount the binary and the rclone config directory, e.g. in
   the Backrest compose file:

   ```yaml
   volumes:
     - ./rclone-terabox:/usr/local/bin/rclone-terabox:ro
     - ./rclone:/root/.config/rclone
   ```

   Keep the config directory **writable**: after an automatic re-login
   the backend saves the new cookie there. Add the remote from inside the
   container: `docker exec -it backrest rclone-terabox config`.

3. Packs that `prune` deletes go to the Terabox trash. In testing the
   trash didn't count against the quota, so this is optional: run
   `rclone-terabox cleanup terabox:` now and then to empty it (it empties
   the **whole** trash of the account).

If a backup fails with **`terabox: cookie rejected`**, the session
expired and the automatic login didn't work (usually a CAPTCHA). Run
`rclone config reconnect terabox:` or paste a browser cookie as above;
nothing in the repository is lost.

More in [Using with restic and Backrest](docs/terabox.md#using-with-restic-and-backrest).

## Good to know

- **4 GiB file limit** on free accounts (128 GiB on premium).
- **Hashes:** `md5` only for files up to 4 MiB; a `terabox` block hash
  for every file.
- **No emoji in file names**: Terabox refuses them.
- **Names are case-insensitive.**
- **No streaming uploads**: `rcat` doesn't work, and `mount`/`serve`
  need `--vfs-cache-mode writes` (or `full`).
- **Logins are rare on purpose**: the stored cookie lasts about a year,
  and frequent logins make Terabox ask for CAPTCHAs.
- **Don't share debug logs** made with `--dump headers` or
  `--dump bodies`: they contain your session cookie.

## Development

```console
go build ./... && go vet ./... && go test -race ./...
```

Integration tests need a throwaway account configured as remote
`TestTerabox:`; see [Development and testing](docs/terabox.md#development-and-testing).

## License and disclaimer

MIT, see [LICENSE](LICENSE). rclone itself is MIT too.

This project is not affiliated with, endorsed by or supported by
Terabox. It uses an unofficial API: use it at your own risk and within
Terabox's terms of service.
