FROM golang:1.23-alpine AS builder

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/ggcache ./cmd/ggcache
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/ggcache-cli ./cmd/ggcache-cli

FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=builder /out/ggcache /usr/local/bin/ggcache
COPY --from=builder /out/ggcache-cli /usr/local/bin/ggcache-cli

EXPOSE 9001 2112 6060
ENTRYPOINT ["/usr/local/bin/ggcache"]
