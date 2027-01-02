# syntax=docker/dockerfile:1

ARG GO_VERSION=1.26.12

FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-alpine AS build-base

WORKDIR /src

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download && go mod verify

COPY internal/ ./internal/
COPY migrations/ ./migrations/
COPY services/ ./services/

FROM build-base AS build-api
ARG TARGETOS
ARG TARGETARCH
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w -buildid=" -o /out/accordrail-api ./services/api

FROM build-base AS build-worker
ARG TARGETOS
ARG TARGETARCH
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w -buildid=" -o /out/accordrail-worker ./services/worker

FROM build-base AS build-migrate
ARG TARGETOS
ARG TARGETARCH
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w -buildid=" -o /out/accordrail-migrate ./services/migrate

FROM gcr.io/distroless/static-debian12:nonroot AS api
COPY --from=build-api /out/accordrail-api /accordrail-api
USER nonroot:nonroot
EXPOSE 8080
ENTRYPOINT ["/accordrail-api"]

FROM gcr.io/distroless/static-debian12:nonroot AS worker
COPY --from=build-worker /out/accordrail-worker /accordrail-worker
USER nonroot:nonroot
ENTRYPOINT ["/accordrail-worker"]

FROM gcr.io/distroless/static-debian12:nonroot AS migrate
COPY --from=build-migrate /out/accordrail-migrate /accordrail-migrate
USER nonroot:nonroot
ENTRYPOINT ["/accordrail-migrate"]
CMD ["up"]
