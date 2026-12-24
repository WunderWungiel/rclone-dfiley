# dfiley.com web API notes (recon, 2026-12-16)

No public API. The site is a Laravel file-sharing script (session cookie named
`filebob_user_session`, so most likely Vironeer's "FileBob"), using jQuery and Dropzone.
The backend has to speak the same HTTP calls the web UI makes.

## Auth
- Laravel session cookie (`filebob_user_session`) + `XSRF-TOKEN` cookie.
- CSRF token from `<meta name="csrf-token">`, sent as the `X-CSRF-TOKEN` header (AJAX)
  or the `_token` form field.
- Login: `POST /login` with `_token`, `email`, `password`, `remember`; no captcha seen.
- Logout: `POST /logout` with `_token`.
- With 2FA, signed-in pages redirect to `/checkpoint/2fa/verify`. It takes a form
  `POST` with `_token` and `otp_code` (6 digits), and success redirects to
  `/user/dashboard`. A new session from the `remember_web_*` cookie alone has to
  pass it again (tested).
- Sessions last 2 hours (`filebob_user_session` max-age=7200); `remember=on` adds a
  `remember_web_*` cookie (400 days). Re-login after a real expiry has not been tested.

## Account limits (`getUploadConfig` JS object on the home page, logged in)
- `clientReminingSpace`: 2097152000000 bytes (~1.91 TiB, the account's space limit). Used for About().
- `maxFileSize`: 6421479424 (5.98 GiB). Larger files need rclone's `chunker` wrapper.
- `chunkSize`: 94371840 (90 MiB), `forceChunking: true` (every upload is chunked).
- `maxUploadFiles`: 10 per batch; no blocked file types.

## Upload

**2026-12-17:** the site enabled `directUpload` in `uploadConfig`; the old
`POST /upload` endpoint now returns HTTP 500. The web UI uses the direct
upload flow below; this backend does the same.

### Direct upload
Headers: `X-CSRF-TOKEN`, `X-Requested-With: XMLHttpRequest`, `Accept: application/json`.
1. `POST /upload/direct` (form: `name`, `size`, `password`, `upload_auto_delete`)
   returns `{"type":"success","token":"...","part_size":94371840,"parts":[{"part_number":1,"url":"<presigned PUT>"}, ...]}`.
2. `PUT` each part's bytes to its presigned URL; response `ETag` header is
   collected as `{"part_number":n,"etag":"..."}`.
3. `POST /upload/direct/complete` (form: `token`, `parts` = JSON array of
   `{part_number, etag}`) returns the same success JSON as the old upload:
   `{"type":"success","download_id":"download_<ID>","download_link":"https://dfiley.com/<ID>/file",...}`.
4. `POST /upload/direct/abort` (form: `token`) aborts an incomplete upload.

### Legacy multipart upload (no longer accepted)
Fields, in the order Dropzone sends them:
```
dzuuid=<uuid v4, same for all chunks>  dzchunkindex=0..n-1
dztotalfilesize=<bytes>  dzchunksize=94371840  dztotalchunkcount=n
dzchunkbyteoffset=<offset>  size=<bytes>  password=  upload_auto_delete=0
file=<chunk bytes, filename = original name>
```
- `upload_auto_delete`: 0 = never (we must always send 0). 4 = 1 hour (used for the probe).
- Last chunk response: `{"type":"success","download_id":"download_<ID>","download_link":"https://dfiley.com/<ID>/file","preview_id":null,"preview_link":null}`.
  File ID = 15 chars, e.g. `aaaaaaaaaaaaaaa`.
- The first attempt failed with ERR_CONNECTION_CLOSED, and Dropzone's retry succeeded:
  chunk retries are required.
- The live integration suite confirmed that the server rejects zero-byte uploads.

## List: `GET /user/files` (HTML only, `?search=` filter)
- Card per file: `input#<ID>`, `.filemanager-file-title` = name, then a size like "51 B"
  (human-readable only!) and a date like "Dec 16, 2026 11:16 PM" (to the minute).
- `data-share` JSON on the Share link: filename, download_link, preview_link.
- Pagination: 20 files per page, `?page=N`, with an empty page past the end.

## Rename / edit: `POST /user/files/<ID>/update` (form)
- `_token`, `filename`, `access_status` (1 public / 0 private), `password` (empty = none).
- **Slashes are accepted**: `dir1/sub/probe.txt` was stored and listed as-is. The list is
  flat, so folders can be faked as name prefixes, and a rename is one call.

## Delete
- One file: `POST /user/files/<ID>/delete` with `_token`, `_method=DELETE`.
- Many: `POST /user/files/delete/all` with `_token`, `ids=a,b`.

## Download
1. `POST /<ID>/download/create` (CSRF header), no wait needed despite the 5 s page countdown.
   It returns `{"type":"success","download_link":"https://dfiley.com/download/<ID>/<13-char token>/<filename>"}`.
2. The link redirects to a presigned Cloudflare R2 URL. Private files require
   the logged-in session for this first GET. For names containing virtual
   folders, use the basename in the last URL segment and keep the file ID
   and token. The live test returned HTTP 404 when that segment contained
   the full path.
3. R2 supports Range: `206`, `Content-Range: bytes 5-14/51`, `Accept-Ranges: bytes`.
   `ETag` = MD5 of the content (checked on a small file; may be `md5-N` for multipart objects).
   `Content-Length` gives the exact size.

## Exact sizes and modtimes
The list gives neither. Sizes: download/create + 1-byte ranged GET, cached by file ID
(as in the chomikuj backend). Modtimes: not supported. Names stay original.

## Probe results (cmd/dfiley-probe, 2026-12-16)
- Upload keeps only the base name: `a/sub/upload.txt` is stored as `upload.txt`.
- Upload refuses names with no extension (also a bare trailing `.`): HTTP body
  `{"type":"error","msg":"You cannot upload files of this type."}`. `.txt .bin .zip .exe .sh .php
  .html .js .partial .zzqq` are accepted. So: upload under a safe name (`.bin`), then rename.
- Rename keeps everything tried, including `/` (leading, trailing, doubled, `..`), `\ ~ | # % ? * : " < >`,
  Unicode, emoji, tab, newline, control characters, leading and trailing dot.
  Only leading and trailing spaces are trimmed (other whitespace at the ends: not tested).
- Rename answers 302 to /user/files. Longer names are silently cut to 255 characters (not bytes),
  and that limit covers the whole path.
- Form submissions use a `Referer` pointing to `/user/files`. The live Move
  and DirMove checks received an unexpected 302 without that header.
- List: 20 files per page, `?page=N`, an empty page past the end. No `data-share` for these files:
  read the checkbox `id` and the following `.filemanager-file-title`.
- `delete/all`: `ids=a,b` works. `ids[]=` gives HTTP 500; a JSON array gives 302 but deletes nothing,
  so always verify rather than trust the status.
- Multi-chunk upload (95 MiB) works. Its ETag is multipart (`...-19`), so not an MD5 of the content.
  A 1-byte ranged GET returns the exact size in `Content-Range`.

## Check on 2026-12-24
- Unchanged, tested live: login, listing, direct upload (one part), edit form, rename,
  download with and without a range, delete, `delete/all`, free space.
- The new upload's edit form shows `access_status` 1 (public) until the rename sets it to 0.
- `getUploadConfig` quotes its numbers. The site's JS parses `part_size` with `parseInt`,
  so the backend accepts numbers and strings.
- Errors: the uploader reads `msg`, the download page reads `error`.
- The pager links to the last page (`1 2 ... 148 149`), newest files first. Pages past the end
  are empty with HTTP 200. A page takes about 0.45 s; reading 149 pages took 73 s one
  at a time and 22 s with 4 at once.
