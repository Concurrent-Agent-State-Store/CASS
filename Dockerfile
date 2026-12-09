# Multi-stage build: small final image with just the storage binary.
# The build stage pulls in the module and compiles cmd/storage; the run stage
# is distroless-sized (alpine with wget for the healthcheck).
FROM golang:1.26-alpine AS build
WORKDIR /src
# Cache deps independently of code changes.
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# CGO off makes the binary static so a scratch or alpine image can run it.
RUN CGO_ENABLED=0 go build -ldflags "-s -w" -o /out/storage ./cmd/storage

FROM alpine:3.20
# wget is in alpine's busybox and lets HEALTHCHECK hit /healthz without
# adding curl. Running as non-root is safer; /data must be writable, so
# chown it to the runtime user before we switch.
RUN addgroup -S cass && adduser -S -G cass cass \
 && mkdir -p /data && chown cass:cass /data
COPY --from=build /out/storage /usr/local/bin/storage
USER cass
VOLUME ["/data"]
EXPOSE 8080
HEALTHCHECK --interval=2s --timeout=1s --retries=10 --start-period=2s \
  CMD wget -qO- http://127.0.0.1:8080/healthz >/dev/null || exit 1
ENTRYPOINT ["/usr/local/bin/storage"]
CMD ["--port=8080", "--data-dir=/data", "--shards=/etc/cass/shards.json"]
