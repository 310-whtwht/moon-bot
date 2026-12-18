# Build context: repository root (docker-compose.jepxrecorder.yml
# sets it). No credentials are used; the only network access is
# one GET per day (max 3 on failure) to www.jepx.jp.
FROM golang:1.24-alpine AS build

WORKDIR /src
COPY apps/jepxrecorder/go.mod apps/jepxrecorder/
WORKDIR /src/apps/jepxrecorder
RUN go mod download

WORKDIR /src
COPY apps/jepxrecorder apps/jepxrecorder
WORKDIR /src/apps/jepxrecorder
RUN CGO_ENABLED=0 go build -o /out/jepxrecorder .

FROM alpine:3.20

# Provenance label: the build caller passes the source commit via
# --build-arg GIT_COMMIT=$(git rev-parse HEAD) (compose forwards the
# GIT_COMMIT / GIT_DIRTY environment variables; see
# docs/build-provenance.md). "unknown" means the caller did not record
# it; it does not mean the tree was clean.
ARG GIT_COMMIT=unknown
ARG GIT_DIRTY=unknown
LABEL org.opencontainers.image.revision="$GIT_COMMIT" \
      jp.aoyamacreate.moon-bot.git-dirty="$GIT_DIRTY"

RUN apk add --no-cache ca-certificates tzdata
COPY --from=build /out/jepxrecorder /usr/local/bin/jepxrecorder
ENTRYPOINT ["jepxrecorder"]
