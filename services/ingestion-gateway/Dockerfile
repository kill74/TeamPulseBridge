# syntax=docker/dockerfile:1.7

FROM --platform=$BUILDPLATFORM golang:1.27.4-alpine AS builder
# Cross-compile for the target platform (BuildKit populates TARGETOS/
# TARGETARCH from --platform when the ARGs are declared without defaults;
# the shell expansions in RUN fall back to linux/amd64 when unset).
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} go build -trimpath -ldflags="-s -w" -o /out/ingestion-gateway ./cmd/server \
    && CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} go build -trimpath -ldflags="-s -w" -o /out/eventstore ./cmd/eventstore

FROM gcr.io/distroless/static-debian13:nonroot
WORKDIR /app
COPY --from=builder /out/ingestion-gateway /app/ingestion-gateway
COPY --from=builder /out/eventstore /app/eventstore
COPY --from=builder /src/internal/schema/schemas /app/internal/schema/schemas

# Go's runtime defaults are cgroup-aware (memory/CPU limits are picked up
# from the container's cgroup), so no hardcoded memory/CPU env overrides are
# set here; single-stack traces keep crash logs small.
# NOTE: no HEALTHCHECK here (distroless has no shell/wget); orchestrate via
# Kubernetes liveness/readiness probes on /livez and /readyz instead.
ENV GOTRACEBACK=single
EXPOSE 8080
USER nonroot:nonroot
# Exec form preserves signals for graceful 30s drain.
ENTRYPOINT ["/app/ingestion-gateway"]
