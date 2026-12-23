# Build natively on the runner and cross-compile; no QEMU emulation.
# Base images are pinned by digest (tag kept for Dependabot, which bumps both).
FROM --platform=$BUILDPLATFORM golang:1.27-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/tspages ./cmd/tspages

# Runs as root so bind-mounted data dirs (e.g. on Synology) are writable.
# tsnet is userspace networking: no NET_ADMIN or /dev/net/tun needed.
FROM gcr.io/distroless/static-debian12:latest@sha256:d75cdd72874d4790092fcb1b058493ecf6bb5bf2b2b897045b00ff01d91843f2
COPY --from=build /out/tspages /usr/local/bin/tspages
COPY LICENSE /usr/share/doc/tspages/LICENSE
VOLUME /data
ENV TSPAGES_DATA=/data
ENTRYPOINT ["/usr/local/bin/tspages"]
CMD ["serve"]
