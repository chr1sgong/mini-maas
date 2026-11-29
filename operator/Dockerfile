# Multi-target Dockerfile for mini-maas operator (default target: manager) and autoscaler.
# Build manager:    docker build -t mini-maas/operator:local operator
# Build autoscaler: docker build --target autoscaler -t mini-maas/autoscaler:local operator
ARG BASE_IMAGE=golang:1.26-alpine
ARG RUNTIME_IMAGE=alpine:3.21

FROM ${BASE_IMAGE} AS builder
ARG TARGETOS=linux
ARG TARGETARCH=amd64

WORKDIR /workspace
COPY go.mod go.sum ./
RUN go mod download

COPY . .

FROM builder AS build-manager
ARG TARGETOS=linux
ARG TARGETARCH=amd64
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o /out/manager cmd/main.go

FROM builder AS build-autoscaler
ARG TARGETOS=linux
ARG TARGETARCH=amd64
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o /out/autoscaler cmd/autoscaler/main.go

FROM ${RUNTIME_IMAGE} AS autoscaler
RUN adduser -D -u 65532 nonroot
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build-autoscaler /out/autoscaler /autoscaler
USER 65532:65532
ENTRYPOINT ["/autoscaler"]

FROM ${RUNTIME_IMAGE} AS manager
RUN adduser -D -u 65532 nonroot
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build-manager /out/manager /manager
USER 65532:65532
ENTRYPOINT ["/manager"]
