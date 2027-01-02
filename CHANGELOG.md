# Changelog

All notable changes to gox-packages are documented here.
Format follows [Keep a Changelog](https://keepachangelog.com/en/1.0.0/).

---

## [Unreleased]

### Added

- **kms** — `Transit` driver for OpenBao and Vault's transit engine (`KMS_DRIVER=transit`): token or Kubernetes auth, a CA file, a namespace header; aad bound through derived keys' context; `Health`, `Login`, `Key` for install checks. `Rewrapper` and `kms.Rewrap` (transit's in-server `rewrap`, else unwrap and wrap), `Chain` (move from one driver to another), `Probe` (a wrap/unwrap round trip that checks the aad binding), `Driver`, and `ErrUnavailable`/`ErrDenied`. Standard library only
- **blobs** — `S3Provider` now fully implemented with `aws-sdk-go-v2`; supports custom endpoints (MinIO, Wasabi) and static credentials; `BlobsConfig` gains `S3AccessKey` / `S3SecretKey`
- **core** — `image` package: `Service.New(Options)` generates SVG images in solid, gradient, and pixel (8×8 block) variants

### Fixed

- **blobs** — the `s3` driver's `CompleteMultipart` works on services that keep no part checksums (Ceph RGW before Squid, e.g. Linode Object Storage): `UploadPart` writes a marker per part under `.os-multipart/` (hidden from `List`, deleted on complete and abort) that the completion checks; `s3test` gains `NoPartChecksums`; `storetest` gains `Config.MinPartSize` for real S3 services, and its streaming test takes its memory baseline after the write

---

## transcode v0.1.0 — first release

- A queue worker, with its own container image, that turns video into an HLS ladder with an audio-only rendition, audio into AAC and Opus, pictures into WebP and AVIF, and Office documents into PDF. Jobs are submitted in the caller's transaction and report progress, a result or a reason, and an outbox event

## blobs v0.0.12 — S3 from settings, image versions, untrusted files

- `BLOBS_BACKEND=s3` works: `backend.FromEnv` reads `S3_*` and `Open` names every setting that is missing. `objectstore.DirectGet`/`DirectPut` give the bucket's own expiring URLs (`s3.Store.PresignGet` is new) and respect `ForWorkspace`. `images`: widths and a thumbnail in WebP and AVIF, with pixel limits, orientation applied and metadata removed. `tool`: runs a program on an untrusted file

## core v0.0.35 — leaving a room; sessions for one workspace

- `ws`: `Expel(namespace, room, subject)` takes a person's connections out of a room on every node, for when they lose the right to be in it; rooms were checked only on joining
- `ws`: `Recheck` drops connections that may no longer be in a room
- `auth`: a session limited to one workspace (claim `bound`) never administers the platform, not even the root account's

---

## Previous

See [../VERIFY.md](../VERIFY.md) for the full feature-parity audit with ntx-packages.
