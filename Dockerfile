# The shared server (see docs/SERVER.md). Base images are pinned by digest.
FROM golang:1.27.4@sha256:6c84d962396dfb090cedb41e7ec9e9f979888641bb159a317a2bcb11c4f99bd5 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download && go mod verify
COPY . .
ARG VERSION=dev
# TAGS=fakephone makes a test image with a pretend phone. Never use it for real.
ARG TAGS=
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build CGO_ENABLED=0 go build -trimpath -tags "$TAGS" -ldflags "-s -w -X main.version=$VERSION" -o /gm-reader ./cmd/gm-reader

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=build /gm-reader /gm-reader
ENV GM_READER_HOME=/data
ENTRYPOINT ["/gm-reader"]
CMD ["serve", "--http", "--private-addr", "0.0.0.0:8460"]
