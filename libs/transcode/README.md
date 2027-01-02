# gox-packages/transcode

Turns uploads into what a browser can play or show, in a queue worker of its own.

| Kind | In | Out |
|------|----|-----|
| `video` | MP4, MOV, WebM, Matroska, AVI, MPEG, FLV, ASF, 3GP… | HLS (fMP4, H.264): 144p, 240p, 360p and 720p, never larger than the source, and one AAC rendition the others share, which is also offered as audio alone |
| `audio` | the same, plus MP3, WAV, FLAC, Ogg, AAC, AIFF, AMR, CAF | AAC (`audio.m4a`) and Opus (`audio.webm`) |
| `image` | JPEG, PNG, GIF, WebP | WebP and AVIF at several widths and a thumbnail (`blobs/images`) |
| `document` | Word, Excel, PowerPoint (old and new), OpenDocument, RTF | PDF, through LibreOffice |

Titles, locations and other metadata of recordings and pictures are not copied. LibreOffice does carry a
document's title and author into the PDF.

## In the app

```go
_ = transcode.Migrate(db) // the job table; the queue module and outbox.Migrate make theirs
_ = outbox.Migrate(db)

err := db.Transaction(func(tx *gorm.DB) error {
    // … record the upload …
    job, err := transcode.Submit(tx, transcode.Request{
        WorkspaceID: ws, Kind: transcode.KindVideo, Ref: resourceID,
        SourceKey: "ws/" + ws + "/uploads/" + id, OutputPrefix: "ws/" + ws + "/media",
    })
    return err
})

job, err := transcode.Get(db, ws, jobID) // Status, Progress (0–100), FailureCode, FailureReason
result, err := job.Results()             // keys of the playlist, renditions, images or PDF; Bytes for metering
```

- `Submit` commits or rolls back with the caller's transaction. With `Request.ID` it is idempotent.
- `Cancel` stops a queued or running job; `Retry` queues a failed or cancelled one again; `RemoveOutputs`
  deletes what a job wrote.
- Every end adds an outbox event in the same transaction: `transcode.completed` or `transcode.failed`
  (payload `transcode.Event`). An `outbox.Relay` in the app delivers it.
- `FailureReason` is a sentence for the person who uploaded the file. `FailureCode` is one of `unsupported`,
  `damaged`, `protected` (a password), `too_large`, `too_long`, `timeout`, `source_missing`, `internal`.
  The tool's own output goes to the worker's log only.

## The worker

`cmd/transcode-worker` is the program and `Dockerfile` its image, with ffmpeg, cwebp, avifenc, LibreOffice
and fonts. It uses the app's database and object store:

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o build/linux-amd64/transcode-worker ./cmd/transcode-worker
docker build --platform linux/amd64 -t transcode-worker .
docker run --read-only --tmpfs /tmp -v transcode-work:/work --memory 4g --cpus 2 --pids-limit 512 \
  --cap-drop ALL --security-opt no-new-privileges --env-file worker.env transcode-worker
```

| Variable | Meaning |
|----------|---------|
| `DATABASE_URL`, or `DB_HOST`, `DB_PORT`, `DB_USER`, `DB_PASS`, `DB_NAME`, `DB_SSLMODE` | the app's Postgres database |
| `BLOBS_*`, `S3_*` | the app's object store, as for `blobs/objectstore/backend`. `BLOBS_PRESIGN_SECRET` is not needed |
| `TRANSCODE_KINDS` | `video,audio,image,document`: run several workers with different kinds to scale them apart |
| `TRANSCODE_CONCURRENCY` | jobs of each kind at once (1) |
| `TRANSCODE_THREADS` | threads per encoder (the tool decides) |
| `TRANSCODE_TMP` | folder for work in progress; needs room for the largest source plus `TRANSCODE_MAX_OUTPUT_BYTES` |
| `TRANSCODE_ISOLATE` | `auto` (default), `on` (refuse to start if it cannot be done), `off`: see below |
| `TRANSCODE_MAX_VIDEO_BYTES`, `_AUDIO_`, `_IMAGE_`, `_DOCUMENT_` | largest source: 4 GiB, 1 GiB, 25 MiB, 100 MiB |
| `TRANSCODE_MAX_OUTPUT_BYTES`, `TRANSCODE_MAX_MINUTES`, `TRANSCODE_MAX_PIXELS` | 8 GiB, 360, 40 million. A longer recording fails, also when the file does not say how long it is; it is never cut |
| `TRANSCODE_MAX_MEMORY_BYTES` | address space per tool, Linux (none; limit the container instead) |
| `TRANSCODE_FFMPEG`, `_FFPROBE`, `_SOFFICE`, `_CWEBP`, `_AVIFENC` | other paths to the programs |

An app can also run a worker in its own process: `for _, h := range (&transcode.Worker{…}).Handlers() { queue.Process(h) }`.

**Tries.** A file that cannot be converted fails at once. Storage or database trouble, a tool killed for
memory and a worker that died are tried three times. Each try writes to a folder of its own
(`<OutputPrefix>/<job ID>/<attempt>/`), the job names the winning one, and the others are removed. A worker that
lost its job (cancelled, or taken over) notices within seconds, stops and tidies up. On SIGTERM the job goes
back to the queue without losing a try. What a killed worker leaves on disk goes before the next job starts:
each job's folder is locked while in use, so a folder without a lock is known to be left over (`Worker.ClearTemp`).

## Files from strangers

- A job reads and writes only through `objectstore.ForWorkspace`, and only below its own folder.
- Programs run without a shell, with a fixed list of flags, file names chosen here, an empty environment, a
  private folder, and limits on time and disk (`blobs/tool`); on Linux also on CPU time and file size.
- ffmpeg may open files only (no network protocols) and only real containers: playlists, concat scripts,
  DASH and SDP, which name other files and addresses, are refused.
- Documents are recognised by their contents before LibreOffice sees them, and unpacked once to catch zip
  bombs. Its profile has macros off, links not updated and web requests sent to a proxy that is not there.
- **Network.** A document can still name a remote picture, and LibreOffice is large. With `TRANSCODE_ISOLATE`
  the converters run in a network namespace with nothing in it. Docker's default seccomp profile forbids
  that; `auto` then logs a warning and goes on. In that case put the worker on a network that reaches
  only the database and the object store, and in particular no cloud metadata address.
- On Linux the worker hides its own memory and environment from the programs it runs. It is the container's
  first process, does an init's work itself, and refuses to start when another process it can read holds the
  same secrets: do not use `docker run --init` or a wrapper script.
- All converters run as one user, so one that a hostile file has taken over could read the files other jobs are
  working on at that moment. Where that matters, run a worker per kind (`TRANSCODE_KINDS`) with
  `TRANSCODE_CONCURRENCY=1`, so that each container has one file at a time.

Not done: HDR video is not tone-mapped (it looks washed out), and only the first video and first audio track are kept.

## Development

```bash
createdb transcode_test && createdb transcode_worker_test
TRANSCODE_TEST_DB_URL="host=/tmp dbname=transcode_test" \
TRANSCODE_WORKER_TEST_DB_URL="host=/tmp dbname=transcode_worker_test" go test ./...   # drops the job, queue and outbox tables first
```

The tests convert real samples with the installed `ffmpeg`, `cwebp` and `avifenc` (they skip without them),
against an in-memory S3. Tests of the real LibreOffice skip without `soffice`, and those of the kernel limits run on
Linux only: `.github/workflows/transcode.yml` runs everything inside the image.
