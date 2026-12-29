# syntax=docker/dockerfile:1

# Sentinel's container images, for amd64, arm64, arm/v7 and arm/v6:
#
#   docker build --target agent    -t sentinel .
#   docker build --target watchdog -t sentinel-watchdog .
#
# Go compiles for every platform on the build machine and the final stages only
# copy files, so an image for a Raspberry Pi builds on any computer:
#
#   docker buildx build --platform linux/arm64 --target agent -t sentinel --load .

FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS source
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

# restic and rclone: pinned versions, checked against their pinned checksums
FROM source AS engines
COPY agent/internal/manifest agent/internal/manifest
ARG TARGETARCH
RUN go run ./agent/internal/manifest/fetch /engines "$TARGETARCH"

FROM source AS build
RUN apk add --no-cache ca-certificates tzdata
COPY . .
ARG TARGETARCH
ARG VERSION=dev
# GOARM=6 makes the 32-bit build run on every Raspberry Pi
RUN CGO_ENABLED=0 GOOS=linux GOARCH="$TARGETARCH" GOARM=6 go build -trimpath \
      -ldflags "-s -w -X github.com/sentinel-backup/sentinel/agent/internal/app.Version=$VERSION -X main.version=$VERSION" \
      -o /out/ ./agent/cmd/sentinel ./watchdog/cmd/sentinel-watchdog

FROM alpine:3.23 AS agent
COPY --from=build /usr/share/zoneinfo /usr/share/zoneinfo
COPY --from=engines /engines /usr/local/lib/sentinel
COPY --from=build /out/sentinel /usr/local/bin/sentinel
ENV SENTINEL_CONTAINER=1
ENTRYPOINT ["sentinel"]
CMD ["daemon"]

# Last, and so the default: hosts that build this repository themselves want the
# watchdog. There is deliberately no VOLUME instruction. State has to survive an
# update, which an anonymous volume only pretends to do.
FROM scratch AS watchdog
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /out/sentinel-watchdog /usr/local/bin/sentinel-watchdog
ENV PATH=/usr/local/bin \
    SENTINEL_WD_CONFIG=/data/watchdog.toml \
    STATE_URL=file:///data/state.json
EXPOSE 8080
HEALTHCHECK --interval=1m --timeout=10s --start-period=10s CMD ["sentinel-watchdog", "healthcheck"]
ENTRYPOINT ["sentinel-watchdog"]
