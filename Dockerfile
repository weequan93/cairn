FROM golang:1.27.5-trixie AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY *.go schema.sql ./
COPY console ./console
COPY site/assets ./site/assets
COPY deploy/vector ./deploy/vector
COPY deploy/cairn-agent ./deploy/cairn-agent
COPY deploy/cloud ./deploy/cloud
COPY sdk/browser ./sdk/browser
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=1 go build -mod=readonly -trimpath -ldflags="-s -w" -o /cairn .

FROM builder AS test-builder
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=1 go test -mod=readonly -trimpath -ldflags="-s -w" -c -o /cairn.test .

FROM debian:trixie-slim AS archive-test
COPY --from=test-builder /cairn.test /usr/local/bin/
USER 65532:65532
ENV GOMEMLIMIT=320MiB CAIRN_TEST_ARCHIVE_LOAD=1
ENTRYPOINT ["/usr/local/bin/cairn.test", "-test.v", "-test.run=^Test(ArchiveGroupLoad|MCPTracePreviewLargeMessages|MCPTracePreviewScopeAndBounds|MCPTracePreviewBuriedFailures|MCPStructuredExceptionPayload|MCPReusedPayloadReferences|MCPReusedIDWithOneSidecar|ConcurrentSmallWrites|GroupCommitMirroredKeys|CrashBoundary)$", "-test.timeout=10m"]

FROM debian:trixie-slim
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=builder /cairn /usr/local/bin/
RUN mkdir -p /var/lib/cairn && chown 65532:65532 /var/lib/cairn && chmod 700 /var/lib/cairn && cairn version
USER 65532:65532
ENV CAIRN_DATA=/var/lib/cairn CAIRN_LISTEN=0.0.0.0 GOMEMLIMIT=320MiB HOME=/var/lib/cairn
EXPOSE 4318
STOPSIGNAL SIGTERM
ENTRYPOINT ["/usr/local/bin/cairn"]
CMD ["serve"]
