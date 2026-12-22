# The Sinuelo runtime: one static binary (the web UI is embedded in it).
# The build stage runs on the build machine and cross-compiles, and the final
# stage runs nothing, so multi-arch builds need no emulation.

FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG TARGETOS TARGETARCH
ARG VERSION=""
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o /out/sinuelo ./cmd/sinuelo
# The working directory, copied with its owner below: `sinuelo dev` writes its
# key here, and a new volume mounted on it inherits the ownership.
RUN mkdir -p /out/data

FROM alpine:3.24
COPY --from=build /out/sinuelo /usr/local/bin/sinuelo
COPY --from=build --chown=65532:65532 /out/data /data
COPY LICENSE /usr/share/licenses/sinuelo/LICENSE
USER 65532:65532
WORKDIR /data
EXPOSE 8090
ENTRYPOINT ["sinuelo"]
CMD ["server"]
