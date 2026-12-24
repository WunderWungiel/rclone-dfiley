# rclone-dfiley

An [rclone](https://rclone.org) backend for [dfiley.com](https://dfiley.com),
built as a custom rclone binary (rclone v1.76.1 plus `dfiley`).

dfiley has no public API, so the backend drives the website's own forms and
pages. Treat it as **experimental**: a change to the site can break it. It
has passed the rclone integration suite and a small (32 MiB) restic trial
against the real service (see [docs/restic-trial.md](docs/restic-trial.md)).

Full reference: [docs/dfiley.md](docs/dfiley.md).

## Build

```console
go build -o rclone .
```

The result is a complete rclone with every stock backend plus `dfiley`.

For Docker images based on Alpine (such as Backrest), build a static
binary, and set `GOARCH` if the target isn't x86_64:

```console
CGO_ENABLED=0 go build -o rclone-dfiley .
```

## Set up a remote

```console
./rclone config
```

Choose `n` (new remote), name it (e.g. `dfiley`), pick type `dfiley`, then
enter the **email** and password of your account.

Then **turn on exact sizes**, by answering yes to the advanced options or
with:

```console
./rclone config update dfiley exact_size=true
```

Without it, file sizes are **unknown (-1)**, so `sync` can't see that a
file changed (see [Sizes](docs/dfiley.md#sizes)).

Check it works:

```console
./rclone lsd dfiley:
```

## Everyday use

```console
./rclone ls dfiley:documents
./rclone copy ~/photos dfiley:photos --transfers 2 --checkers 4
./rclone sync ~/docs dfiley:docs
```

## Backups with restic or Backrest

restic stores its repository on dfiley through `rclone serve restic`.

1. Set `exact_size = true` on the remote (**required**, as above).

2. Point restic at this binary:

   ```console
   restic -r rclone:dfiley:restic \
     -o rclone.program=/usr/local/bin/rclone-dfiley \
     --pack-size 64 \
     init
   ```

See [Using with restic and Backrest](docs/dfiley.md#using-with-restic-and-backrest).

## Good to know

- **Folders are part of the file name.** dfiley has none, so `a/b.txt` is
  one file with that name. Empty folders don't exist.
- **Paths are limited to 255 characters**, folders included.
- **Files are limited to 5.98 GiB** and **can't be empty**.
- **No modification times or hashes.** `sync` compares sizes only, so a
  change that keeps the size goes unnoticed. Without `exact_size` there are
  no sizes either.
- **Treat deletes as permanent.**
- **Replacing a file gives it a new link** and makes it private again.

## Development

```console
go build ./... && go vet ./... && go test ./backend/dfiley/...
```

Integration tests need a throwaway account; see
[Development and testing](docs/dfiley.md#development-and-testing).

## License and disclaimer

MIT, see [LICENSE](LICENSE). rclone itself is MIT too.

This project is not affiliated with, endorsed by or supported by
dfiley.com. It uses the website in an unofficial way: use it at your own
risk and within the site's terms of service.
