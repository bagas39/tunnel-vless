FROM golang:1.26-alpine AS builder
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY *.go ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/tunnel-vless .

FROM alpine:3.20
RUN apk add --no-cache ca-certificates \
    && adduser -D -H -s /sbin/nologin app

COPY --from=builder /out/tunnel-vless /usr/local/bin/tunnel-vless

USER app
ENV MODE=portal \
    TRANSPORT=ws \
    PORT=10000 \
    WS_PATH=/ws \
    REVERSE_DOMAIN=reverse.bridge.internal \
    LOG_LEVEL=warning

EXPOSE 10000
ENTRYPOINT ["/usr/local/bin/tunnel-vless"]
