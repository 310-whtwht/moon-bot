# Build context: repository root (docker compose sets it), because the API
# imports packages/core through a replace directive.
FROM golang:1.24-alpine

# Provenance label: the build caller passes the source commit via
# --build-arg GIT_COMMIT=$(git rev-parse HEAD) (compose forwards the
# GIT_COMMIT / GIT_DIRTY environment variables; see
# docs/build-provenance.md). "unknown" means the caller did not record
# it; it does not mean the tree was clean.
ARG GIT_COMMIT=unknown
ARG GIT_DIRTY=unknown
LABEL org.opencontainers.image.revision="$GIT_COMMIT" \
      jp.aoyamacreate.moon-bot.git-dirty="$GIT_DIRTY"

RUN apk add --no-cache git ca-certificates curl

WORKDIR /src
COPY packages/core/go.mod packages/core/go.sum packages/core/
COPY apps/api/go.mod apps/api/go.sum apps/api/
WORKDIR /src/apps/api
RUN go mod download

WORKDIR /src
COPY packages/core packages/core
COPY apps/api apps/api
WORKDIR /src/apps/api
RUN go build -o /app/main .

WORKDIR /app
EXPOSE 8081
CMD ["./main"]
