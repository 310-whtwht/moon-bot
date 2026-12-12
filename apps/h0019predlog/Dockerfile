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
RUN apk add --no-cache ca-certificates tzdata
COPY --from=build /out/h0019predlog /usr/local/bin/h0019predlog
ENTRYPOINT ["h0019predlog"]
