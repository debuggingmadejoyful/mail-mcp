FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ cmd/
COPY internal/ internal/
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/mail-mcp ./cmd/mail-mcp

FROM alpine:3.21
RUN apk add --no-cache ca-certificates tzdata \
 && adduser -D -H -u 10001 app \
 && mkdir -p /data && chown app:app /data
COPY --from=build /out/mail-mcp /usr/local/bin/mail-mcp
VOLUME ["/data"]
USER app
ENV STORE_DIR=/data \
    MCP_HTTP_ADDR=127.0.0.1:8766 \
    ALLOW_WRITES=false
EXPOSE 8766
ENTRYPOINT ["/usr/local/bin/mail-mcp"]
