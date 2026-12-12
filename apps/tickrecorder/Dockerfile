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
RUN apk add --no-cache ca-certificates tzdata
COPY --from=build /out/tickrecorder /usr/local/bin/tickrecorder
ENTRYPOINT ["tickrecorder"]
