# Live integration and restic trial

Use a configured dfiley test account. The commands create and remove files
under randomly named prefixes.

## rclone integration suite

```sh
RCLONE_CONFIG_TESTDFILEY_ENCODING=Slash,Ctl,LeftSpace,RightSpace,InvalidUtf8,Dot \
go test ./backend/dfiley -count=1 -run '^TestIntegration$' \
  -skip '^TestIntegration$/^FsRmdirNotFound$' \
  -remote TestDfiley: -v -timeout 45m
```

The test enables `exact_size` for the process. The upstream
`FsRmdirNotFound` check expects removal of an absent directory to fail.
Dfiley directories are virtual, and `Rmdir` succeeds once no files
exist under the prefix.

The test command adds the `Ctl` filename encoder so control characters
round-trip through dfiley's form handling and HTML listing. The backend
default preserves the existing interpretation of filenames containing
literal control-picture symbols such as `␁`. Use the test encoding on a
test remote or an account whose filenames were written with that encoding.

On 2026-12-16, rclone v1.76.0 passed 90 live subtests in 257 seconds.
The suite skipped 32 subtests according to backend capabilities and the
command excluded `FsRmdirNotFound`.

## Restic

```sh
go build -o rclone .
REMOTE=TestDfiley: scripts/restic-trial.sh 32M
```

The [trial script](../scripts/restic-trial.sh) enables
`--dfiley-exact-size`, which restic needs to match remote pack sizes
against its index. It initializes a disposable repository through
`rclone serve restic`, takes two snapshots with a change between them,
restores the latest snapshot, compares restored files with the source,
prunes the first snapshot, and runs `restic check --read-data`.

The script prints the scratch path and repository name. It keeps local
source files, restored files, logs, and the generated repository password
in the scratch directory and purges the generated remote prefix on exit.
Set `TRIAL_DIR` to an existing scratch parent to change the location.
Set `RESTIC_BIN` or `RCLONE_BIN` to select the binaries.

### 2026-12-16 results

The trial used restic 0.20.0 and rclone v1.76.0 against dfiley.
The first snapshot held 32 MiB and the second held 32.25 MiB. The
incremental backup stored about 259 KiB of new data.

| Phase | Seconds | Result |
|---|---:|---|
| Init | 11 | Repository initialized |
| First backup | 34 | Snapshot saved |
| Incremental backup | 20 | Snapshot saved |
| List snapshots | 10 | Both snapshots listed |
| Restore | 20 | Contents matched the source byte for byte |
| Forget and prune | 19 | Older snapshot and one unused pack removed |
| Full data check | 24 | All four remaining packs read without errors |

The script purged the trial repository after the check.
