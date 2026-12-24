---
title: "Dfiley"
description: "Rclone docs for dfiley.com"
---

# Dfiley

[dfiley.com](https://dfiley.com) is a file sharing service. This backend is
not part of upstream rclone: build the binary from this repository (see
[README.md](../README.md)).

There is no public API. The backend makes the same requests as the website
(see [api-notes.md](api-notes.md)), so it is **experimental**: a change to
the site can break it.

Paths look like `remote:path`, e.g. `remote:documents/2026`.

## At a glance

| | |
|---|---|
| Modification times | no |
| Hashes | no |
| Exact sizes | only with `exact_size`, otherwise unknown |
| Folders | virtual: part of the file name |
| Trash | none used: treat deletes as permanent |
| Server-side move/rename | yes, files and folders |
| Free space (`rclone about`) | free space only |
| Duplicate names | possible |
| Max file size | 5.98 GiB |
| Max path length | 255 characters |
| Empty files | no |

## Configuration

```console
rclone config
```

Choose `n` (new remote), give it a name, pick type `dfiley`, then enter the
**email** and password of your account. The password is stored obscured.
If the account has 2FA enabled, also enter its TOTP secret key (see
[Two-factor authentication](#two-factor-authentication)).
Answer yes to the advanced options and set `exact_size` to `true`.

```console
rclone lsd remote:
rclone ls remote:documents
rclone copy /home/source remote:backup --transfers 2 --checkers 4
```

## How it behaves

### Sizes

A listing gives sizes rounded for display, such as `1.21 GB`, which rclone
can't use. By default the backend reports files with an **unknown size
(-1)**. With no modification times or hashes either, `sync` and `check` then
can't tell that a file with the same name changed: only new and missing
files are noticed. `rclone size` can't add the files up, and `mount` shows
them as empty.

**Set `exact_size = true`** (or pass `--dfiley-exact-size`) if you use
`sync`, `check`, `mount`, `serve` or restic. Each file then costs a few
small requests (a download link, its redirect and a 1-byte ranged
download), run `--checkers` at a time.

Exact sizes are cached between runs, by account and file ID, in rclone's
cache directory (e.g. `~/.cache/rclone/kv`). A file's content never changes
under one ID, so later runs only ask about new files. In Docker, keep the
cache on a volume (`XDG_CACHE_HOME`).

### Folders

dfiley keeps a flat list of files. The backend stores the whole path as the
file name (`photos/2026/a.jpg`) and shows the parts as folders. So:

- `mkdir` does nothing, and a folder disappears with its last file;
- `rmdir` succeeds for any folder with no files in it, existing or not;
- moving a folder renames every file in it, one by one. If a rename fails,
  the backend tries to rename the others back. Stopping rclone midway
  leaves the folder split;
- a file added on the website with `/` in its name shows up in folders.
  Names with an empty part (`a//b`, a leading or trailing `/`) are skipped
  with a log message.

### Listing

The website shows 20 files per page and can't list one folder, so the
backend reads **the whole account**, one request per 20 files and up to 4 at
a time. An account with 3000 files takes about 20 seconds to read.

The result is cached for 30 seconds, and rclone's own uploads, moves and
deletes update it. Uploads and moves accept a listing up to 5 minutes old, but
check a file they are about to replace or move with the site. If the website
or another rclone adds a file with the same name in that time, both are kept
(`rclone dedupe` can resolve that).

If a page doesn't look as expected, listing fails instead of leaving files
out, so that `sync` can't mistake a change to the site for deleted files.

### Uploads

Files are uploaded directly to the site's storage with its direct-upload API:
the backend asks dfiley for presigned multipart URLs (90 MiB parts), PUTs the
parts to storage, and completes the upload under a temporary
`rclone-<random>.bin` name before renaming it. They are stored private,
without a password and without expiry.

- The size must be known. For input of unknown size (`rclone rcat`), rclone
  buffers or spools it locally first. For `mount`, use
  `--vfs-cache-mode writes` (or `full`).
- Empty files are refused, and so are files over 5.98 GiB (the limit of the
  account tested). The [chunker](https://rclone.org/chunker/) remote should
  work around the size limit, but hasn't been tried.
- To replace a file, the backend uploads the new one, then deletes the old
  one. The new file has a **new ID and link**, and is private.
- If rclone is killed during an upload, a `rclone-<random>.bin` file may be
  left, or two files with one name (`rclone dedupe` can resolve those).

### Renames, moves and deletes

Moves and renames happen on the server and keep the file's link, visibility
and password. `purge` deletes in batches of 20 files. Treat all deletes as
**permanent**.

### File names

Names are kept as they are, apart from the folder scheme above. The limit is
**255 characters for the whole path**, counted after encoding; longer paths
are refused, because the site would cut them short.

The default `encoding` handles leading and trailing spaces and invalid
UTF-8. It doesn't encode control characters. If your names contain any, add
`Ctl`:

```ini
encoding = Slash,Ctl,LeftSpace,RightSpace,InvalidUtf8,Dot
```

Set this before uploading: with `Ctl`, existing names holding symbols such
as `␁` are read differently.

### Sessions

The backend logs in with your email and password and logs in again when the
site rejects the session (cookies last 2 hours). Logging in again after a
real expiry hasn't been tested against the live site.

`--dump` output is switched off for this backend, as it would contain your
password and session.

### Two-factor authentication

Set `otp_secret_key` to the base32 key dfiley shows when you set up an
authenticator app (in a QR code, it is the `secret=` part). If you didn't
keep it, turn 2FA off and on again on the website. rclone then generates the
codes itself, so unattended runs keep working. Spaces and lower case are
accepted.

The key is stored obscured, which is **not encryption**: anyone who reads
your `rclone.conf` has both your password and your second factor. Consider
[encrypting the config file](https://rclone.org/docs/#configuration-encryption).

If the code is rejected, check that your computer's clock is right.

## Using with restic and Backrest

[restic](https://restic.net) can keep its repository on dfiley through
`rclone serve restic`, and [Backrest](https://github.com/garethgeorge/backrest),
a web UI for restic, should work the same way (not tested).

1. **Turn on exact sizes** (required), in the remote's section of
   `rclone.conf`:

   ```ini
   exact_size = true
   ```

2. **Point restic at this binary**, since a stock rclone has no `dfiley`
   backend:

   ```console
   restic -r rclone:remote:restic \
     -o rclone.program=/path/to/this/rclone \
     --pack-size 64 \
     init
   ```

3. **In Backrest**, set the repository URI to `rclone:remote:restic` and add
   the flags:

   ```text
   -o rclone.program=/path/to/this/rclone
   --pack-size 64
   ```

   In Docker, mount the static binary and the rclone config, and keep
   `XDG_CACHE_HOME` on a volume.

A larger `--pack-size` than restic's default 16 MiB means fewer files, which
matters here because every listing reads the whole account.

**Raise restic's timeout on large accounts.** restic gives up on a request
after one minute by default, and some requests have to read the whole
account first. With thousands of files, add `-o rclone.timeout=10m`. When
restic gives up, uploads can be left behind as `rclone-<random>.bin` files.

**Tested only at a small size:** restic 0.20.0 with 32 MiB of data, covering
backup, restore, prune and `check --read-data` (see
[restic-trial.md](restic-trial.md)). Try your own restore before relying on
it, and don't keep the only copy of anything here.

## Options

### Standard options

Here are the Standard options specific to dfiley (Dfiley.com).

#### --dfiley-email

Email address of the dfiley account.

Properties:

- Config:      email
- Env Var:     RCLONE_DFILEY_EMAIL
- Type:        string
- Required:    true

#### --dfiley-password

Password of the dfiley account.

**NB** Input to this must be obscured - see [rclone obscure](/commands/rclone_obscure/).

Properties:

- Config:      password
- Env Var:     RCLONE_DFILEY_PASSWORD
- Type:        string
- Required:    true

#### --dfiley-otp-secret-key

TOTP secret key of the account, if it has 2FA enabled.

This is the base32 key shown when setting up an authenticator app, not a 6-digit code.

**NB** Input to this must be obscured - see [rclone obscure](/commands/rclone_obscure/).

Properties:

- Config:      otp_secret_key
- Env Var:     RCLONE_DFILEY_OTP_SECRET_KEY
- Type:        string
- Required:    false

### Advanced options

Here are the Advanced options specific to dfiley (Dfiley.com).

#### --dfiley-exact-size

Fetch exact file sizes and cache them between runs. By default, sizes are unknown (-1), as listings only have rounded ones. Enable for sync and restic.

Properties:

- Config:      exact_size
- Env Var:     RCLONE_DFILEY_EXACT_SIZE
- Type:        bool
- Default:     false

#### --dfiley-user-agent

User-Agent sent to dfiley.com.

Properties:

- Config:      user_agent
- Env Var:     RCLONE_DFILEY_USER_AGENT
- Type:        string
- Default:     "Mozilla/5.0 (X11; Linux x86_64; rv:140.0) Gecko/20100101 Firefox/140.0"

#### --dfiley-encoding

The encoding for the backend.

See the [encoding section in the overview](/overview/#encoding) for more info.

Properties:

- Config:      encoding
- Env Var:     RCLONE_DFILEY_ENCODING
- Type:        Encoding
- Default:     Slash,LeftSpace,RightSpace,InvalidUtf8,Dot

#### --dfiley-description

Description of the remote.

Properties:

- Config:      description
- Env Var:     RCLONE_DFILEY_DESCRIPTION
- Type:        string
- Required:    false


## Development and testing

Unit tests run against a fake server with sanitised captures:

```console
go build ./... && go vet ./... && go test ./backend/dfiley/...
```

The integration suite needs an **empty throwaway** account, configured as a
remote called `TestDfiley`. Many steps read the whole account, so a full one
also makes the suite very slow. The command and the reason for its settings are in
[restic-trial.md](restic-trial.md), along with the trial script
[`scripts/restic-trial.sh`](../scripts/restic-trial.sh).

### API probe

The probe records raw answers from the site:

```console
go run ./cmd/dfiley-probe -remote TestDfiley
```

It writes `testdata-raw/`, which **holds your account pages**: don't commit
or share it.
