FROM golang:1.21 AS builder

ENV GO111MODULE=on \
  CGO_ENABLED=0 \
  GOOS=linux

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY src/ ./src/

RUN go build \
  -ldflags "-s -w -extldflags '-static'" \
  -o /bin/notehub-dfu \
  ./src/main.go \
  && ls -la /bin/notehub-dfu

FROM scratch

COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=builder /bin/notehub-dfu /notehub-dfu

ENTRYPOINT ["/notehub-dfu"]
