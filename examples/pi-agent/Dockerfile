FROM --platform=$BUILDPLATFORM golang:1.27.4-bookworm AS build
ARG TARGETOS=linux TARGETARCH=amd64
ENV CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN go build -trimpath -o /out/mayfly-harness-pi ./cmd/mayfly-harness-pi \
 && go build -trimpath -o /out/mayfly-agent ./cmd/mayfly-agent \
 && go build -trimpath -o /out/mayfly-harness ./cmd/mayfly-harness

FROM node:26-bookworm-slim
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates git curl ripgrep \
 && rm -rf /var/lib/apt/lists/*
# The CLI is the only package this image adds beyond the standard agent image.
RUN npm install -g @mariozechner/pi-coding-agent@0.73.1 && npm cache clean --force
COPY --from=build /out/mayfly-agent /usr/local/bin/mayfly-agent
COPY --from=build /out/mayfly-harness /usr/local/bin/mayfly-harness
COPY --from=build /out/mayfly-harness-pi /opt/mayfly/harnesses/pi
RUN groupadd --gid 65532 mayfly \
 && useradd --uid 65532 --gid 65532 --no-create-home --shell /usr/sbin/nologin mayfly
# Pi writes no session file with --no-session, and the adapter supplies a
# private agent directory. HOME only needs to exist for its other caches.
ENV HOME=/tmp \
    XDG_CACHE_HOME=/tmp/cache \
    PI_OFFLINE=1
USER 65532:65532
WORKDIR /workspace
ENTRYPOINT ["/usr/local/bin/mayfly-harness"]
