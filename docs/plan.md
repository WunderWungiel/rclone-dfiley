# Plan: rclone-dfiley backend (handoff, 2026-12-16)

## Where we are
- Recon done in the browser; every endpoint is written up in docs/api-notes.md (read it first).
- dfiley is a Laravel "FileBob" site: session cookie + CSRF token, HTML pages, no public API.
- Login: POST /login with `_token`, `email`, `password`, `remember`; no captcha seen.
- Account: ~2 TB free (`clientReminingSpace` 2097152000000), max file 5.98 GiB, uploads in 90 MiB chunks.
- Scaffold builds (rclone v1.76.0): main.go, go.mod/go.sum, backend/dfiley/dfiley.go (options only,
  NewFs returns "not implemented"). Nothing is committed yet: the repo has no commits.

## Decisions
- No folders on dfiley: store the full path in the file name (slashes are kept, list is flat).
- Keep original names. Do NOT encode size/mtime in names.
- Exact sizes the chomikuj way (copy backend/chomikuj/size.go + sizecache.go from ../rclone-chomikuj):
  listing sizes are rounded ("1.21 GB"), so get exact size via download/create + 1-byte ranged GET,
  cache it by file ID (persisted, keyed by account); `exact_size` ON by default (restic needs it).
- No modtimes (only upload time to the minute); no hashes for now (R2 ETag = MD5 for small files only).
- Leave ../rclone-chomikuj untouched.

## Next steps
1. Commit the scaffold and docs (plan.md, api-notes.md) on main.
2. DONE (results in api-notes.md). Probe on a test file: max file name length, which characters survive a rename
   (`~ | # %`, spaces, Unicode, leading dot), and set the encoder to match.
3. DONE except session lifetime. Probe: /user/files pagination (`?page=N`?), page size, `delete/all` `ids` format,
   a multi-chunk upload (>90 MiB), session lifetime / re-login.
4. DONE. Client: login, CSRF refresh, pacer + retries (a chunk POST got ERR_CONNECTION_CLOSED once).
5. DONE. List: parse paginated /user/files HTML into objects and cache directories synthesized
   from name prefixes. Sizes use the rounded listing values until step 10.
6. DONE. Read: download/create -> 302 to presigned R2 URL -> full or ranged GET.
7. DONE. Put: chunked upload under a temporary `.bin` name (extensionless names are refused),
   `upload_auto_delete=0`, then rename to the full path; overwrite = upload, delete old.
   Refuse paths over 255 characters (the server silently cuts them).
8. DONE. Server-side Move via /user/files/<ID>/update. DirMove renames every file under the prefix.
9. DONE. Remove, Purge (delete/all), About (free bytes from getUploadConfig); empty dirs not persisted.
10. DONE. Exact sizes by default from a one-byte ranged GET, persisted by account and file ID.
    Disable `exact_size` to use the rounded listing sizes. Unit tests replay sanitized HTML and JSON captures.
11. rclone integration suite, then restic trial (scripts/restic-trial.sh, docs/restic-trial.md).
12. README.md and docs/dfiley.md modelled on the chomikuj docs.

## Watch out
- Uploads with auto-delete != 0 vanish: always send 0.
- Don't print the CSRF token or cookies in tool output; the Chrome extension blocks it anyway.
