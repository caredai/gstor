# syntax=docker/dockerfile:1
# Builds the gstor server image. Build from the repository root:
#
#	docker build -f apps/server/Dockerfile -t gstor .

ARG GO_VERSION=1.27.2

FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-alpine AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
# The server module replaces its in-repo dependencies with relative paths,
# so it builds with GOWORK=off from the libraries alone.
COPY libs/ libs/
COPY apps/server/ apps/server/
WORKDIR /src/apps/server
ENV CGO_ENABLED=0 GOWORK=off GOFLAGS=-trimpath
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    GOOS=$TARGETOS GOARCH=$TARGETARCH go build -ldflags="-s -w" -o /out/gstor ./cmd/gstor

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/gstor /usr/local/bin/gstor
USER nonroot:nonroot
EXPOSE 5000 5001
HEALTHCHECK --interval=10s --timeout=6s --start-period=10s --retries=3 CMD ["gstor", "health"]
ENTRYPOINT ["gstor"]
CMD ["serve"]
