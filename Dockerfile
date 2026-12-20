# syntax=docker/dockerfile:1

# ---------- build stage ----------
# Pure-Go stdlib app: CGO is disabled so the result is a fully static binary
# that runs on distroless/static (no libc, no shell).
FROM golang:1.27.4-bookworm AS build

WORKDIR /src

COPY go.mod ./
COPY *.go ./

RUN mkdir -p /out/data \
 && CGO_ENABLED=0 GOOS=linux go build \
      -trimpath \
      -ldflags="-s -w" \
      -o /out/tempfile .

# ---------- runtime stage ----------
# distroless/static-debian12:nonroot -> only the binary, CA certs, tzdata,
# /etc/passwd with uid/gid 65532, and no package manager/shell.
FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=build /out/tempfile /usr/local/bin/tempfile

# /data is owned by the nonroot user (65532) so the app can write to it.
# The app runs as nonroot, so it cannot create directories on most host
# mountpoints; TEMPFILE_DIR=/data pins storage to this volume.
# Unset TEMPFILE_DIR (e.g. `-e TEMPFILE_DIR=`) to use the built-in boot-time
# auto-detect of the largest writable disk mountpoint instead.
COPY --from=build --chown=65532:65532 /out/data /data

# Port dipatok di :8080 supaya cocok dengan health check platform (GET /healthz
# di port 8080), apa pun nilai env PORT yang disuntik platform. Override dengan
# -e TEMPFILE_ADDR=:port lain kalau perlu.
ENV TEMPFILE_ADDR=:8080 \
    TEMPFILE_DIR=/data \
    TEMPFILE_TTL=1h \
    TEMPFILE_CLEANUP_INTERVAL=30s

VOLUME ["/data"]
EXPOSE 8080

# No HEALTHCHECK here on purpose: distroless has no shell or curl.
# Probe over HTTP instead: GET /healthz
ENTRYPOINT ["/usr/local/bin/tempfile"]
