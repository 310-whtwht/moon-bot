# Build context: repository root (docker-compose.h0019predlog.yml
# sets it), because the logger imports packages/core through a
# replace directive.
FROM golang:1.24-alpine AS build

WORKDIR /src
COPY packages/core/go.mod packages/core/go.sum packages/core/
COPY apps/h0019predlog/go.mod apps/h0019predlog/
WORKDIR /src/apps/h0019predlog
RUN go mod download

WORKDIR /src
COPY packages/core packages/core
COPY apps/h0019predlog apps/h0019predlog
WORKDIR /src/apps/h0019predlog
RUN CGO_ENABLED=0 go build -o /out/h0019predlog .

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
COPY --from=build /out/h0019predlog /usr/local/bin/h0019predlog
ENTRYPOINT ["h0019predlog"]
