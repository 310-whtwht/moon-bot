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
RUN apk add --no-cache ca-certificates tzdata
COPY --from=build /out/weatherrecorder /usr/local/bin/weatherrecorder
ENTRYPOINT ["weatherrecorder"]
