# Build context: repository root (docker-compose.tickrecorder.yml sets
# it), because the recorder imports packages/core through a replace
# directive.
FROM golang:1.24-alpine AS build

WORKDIR /src
COPY packages/core/go.mod packages/core/go.sum packages/core/
COPY apps/tickrecorder/go.mod apps/tickrecorder/go.sum apps/tickrecorder/
WORKDIR /src/apps/tickrecorder
RUN go mod download

WORKDIR /src
COPY packages/core packages/core
COPY apps/tickrecorder apps/tickrecorder
WORKDIR /src/apps/tickrecorder
RUN CGO_ENABLED=0 go build -o /out/tickrecorder .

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
COPY --from=build /out/tickrecorder /usr/local/bin/tickrecorder
ENTRYPOINT ["tickrecorder"]
