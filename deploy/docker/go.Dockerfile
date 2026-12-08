# syntax=docker/dockerfile:1
# One Dockerfile, one image per Go service: build with --target collector|monitor|migrate|exporter.
FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY gen/go ./gen/go
COPY pkg ./pkg
COPY cmd ./cmd
# Reported by /healthz and the web UI (pkg/buildinfo). The build context has no .git, so pass
# them: --build-arg VERSION=v1.2.3 --build-arg COMMIT=$(git rev-parse HEAD).
ARG VERSION=dev
ARG COMMIT=
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath \
    -ldflags="-s -w -X github.com/nomukaiki/sancho-observer/pkg/buildinfo.Version=${VERSION} -X github.com/nomukaiki/sancho-observer/pkg/buildinfo.Commit=${COMMIT}" \
    -o /out/ ./cmd/collector ./cmd/monitor ./cmd/migrate ./cmd/exporter

FROM gcr.io/distroless/static-debian12:nonroot AS base
USER nonroot:nonroot

FROM base AS collector
COPY --from=build /out/collector /collector
EXPOSE 8081
ENTRYPOINT ["/collector"]

FROM base AS monitor
COPY --from=build /out/monitor /monitor
EXPOSE 8082
ENTRYPOINT ["/monitor"]

FROM base AS migrate
COPY --from=build /out/migrate /migrate
ENTRYPOINT ["/migrate"]

FROM base AS exporter
COPY --from=build /out/exporter /exporter
ENTRYPOINT ["/exporter"]
