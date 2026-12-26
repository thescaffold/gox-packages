# syntax=docker/dockerfile:1.6

# The transcode worker with the programs it runs. The binary is compiled first, so the image
# needs no Go toolchain and no access to the module's dependencies:
#
#   CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o build/linux-amd64/transcode-worker ./cmd/transcode-worker
#   CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o build/linux-arm64/transcode-worker ./cmd/transcode-worker
#   docker buildx build --platform linux/amd64,linux/arm64 -t transcode-worker .
#
# Debian trixie, and whatever ffmpeg, LibreOffice, libavif and libwebp it has. Rebuild often: these
# programs read files from strangers, and their security fixes arrive through apt.
FROM debian:trixie-slim

RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        ca-certificates \
        ffmpeg webp libavif-bin \
        libreoffice-writer-nogui libreoffice-calc-nogui libreoffice-impress-nogui \
        # Metric stand-ins for Calibri, Cambria, Arial and Times, and wide script coverage: without
        # them a document's lines break elsewhere or its text turns to boxes.
        fonts-crosextra-carlito fonts-crosextra-caladea fonts-liberation fonts-dejavu fonts-noto-core \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd --system --gid 10001 app && useradd --system --uid 10001 --gid app --no-create-home app \
    # A folder per job lives here. Mount a volume or a tmpfs with room for the largest source and
    # its results; everything else can be read-only.
    && mkdir -p /work && chown app:app /work

ARG TARGETARCH
COPY build/linux-${TARGETARCH}/transcode-worker /usr/local/bin/transcode-worker

USER app
ENV TRANSCODE_TMP=/work
WORKDIR /work

# Started directly, without tini or a shell: as the first process the worker reaps what LibreOffice's
# launcher leaves behind, and a process in front of it would show its environment, with the secrets,
# to the converters. It refuses to start behind one (docker run --init).
ENTRYPOINT ["/usr/local/bin/transcode-worker"]
