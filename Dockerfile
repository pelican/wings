# Stage 1 (Build)
# Run the builder natively on the build host and let Go cross-compile for the
# target platform, instead of emulating the whole Go toolchain under QEMU.
FROM --platform=$BUILDPLATFORM golang:1.27.4-alpine AS builder

RUN apk add --update --no-cache git make
WORKDIR /app/
COPY go.mod go.sum /app/
RUN go mod download
COPY . /app/
# Declare build args only where they're used: every RUN after an ARG gets it in
# its environment, so declaring VERSION (dev-<sha>) earlier would invalidate the
# cache for apk add / go mod download on every commit, and TARGETARCH would make
# those layers differ per platform.
ARG VERSION
ARG TARGETOS
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build \
    -ldflags="-s -w -X github.com/pelican/wings/system.Version=$VERSION" \
    -v \
    -trimpath \
    -o wings \
    wings.go
RUN echo "ID=\"distroless\"" > /etc/os-release

# Stage 2 (Library for servers that Docker emulates, see the emulation package)
FROM --platform=$BUILDPLATFORM debian:12-slim AS emulation
RUN apt-get update && apt-get install -y --no-install-recommends gcc-x86-64-linux-gnu libc6-dev-amd64-cross
COPY emulation/library/low-memory.c /
ARG TARGETARCH
RUN mkdir -p /out && if [ "$TARGETARCH" = "amd64" ]; then x86_64-linux-gnu-gcc -O2 -s -shared -fPIC -o /out/low-memory.so /low-memory.c; fi

# Stage 3 (Final)
FROM gcr.io/distroless/static:latest
COPY --from=builder /etc/os-release /etc/os-release

COPY --from=builder /app/wings /usr/bin/
COPY --from=emulation /out/ /usr/lib/pelican/
CMD [ "/usr/bin/wings", "--config", "/etc/pelican/config.yml" ]

EXPOSE 8080
