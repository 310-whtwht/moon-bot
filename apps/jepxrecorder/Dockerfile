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
RUN apk add --no-cache ca-certificates tzdata
COPY --from=build /out/jepxrecorder /usr/local/bin/jepxrecorder
ENTRYPOINT ["jepxrecorder"]
