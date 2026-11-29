ARG BASE_IMAGE=golang:1.26-alpine
ARG RUNTIME_IMAGE=alpine:3.21

FROM ${BASE_IMAGE} AS builder
ARG TARGETOS=linux
ARG TARGETARCH=amd64

WORKDIR /src
COPY go.mod .
COPY main.go .
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o /out/fake-vllm .

FROM ${RUNTIME_IMAGE}
RUN adduser -D -u 65532 nonroot
COPY --from=builder /out/fake-vllm /fake-vllm
USER 65532:65532
EXPOSE 8000
ENTRYPOINT ["/fake-vllm"]
