# Build context: repository root (docker-compose.weatherrecorder.yml
# sets it). No credentials are used; the only network access is 4
# small GETs per weekday to www.jma.go.jp.
FROM golang:1.24-alpine AS build

WORKDIR /src
COPY apps/weatherrecorder/go.mod apps/weatherrecorder/
WORKDIR /src/apps/weatherrecorder
RUN go mod download

WORKDIR /src
COPY apps/weatherrecorder apps/weatherrecorder
WORKDIR /src/apps/weatherrecorder
RUN CGO_ENABLED=0 go build -o /out/weatherrecorder .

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
COPY --from=build /out/weatherrecorder /usr/local/bin/weatherrecorder
ENTRYPOINT ["weatherrecorder"]
