FROM golang:1.27-bookworm AS builder

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -o /out/jennah ./jennah \
 && CGO_ENABLED=0 GOOS=linux go build -o /out/jennah-proxy ./jennah-proxy

FROM debian:bookworm-slim AS jennah-proxy
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates && rm -rf /var/lib/apt/lists/*
COPY --from=builder /out/jennah-proxy /usr/local/bin/jennah-proxy
EXPOSE 8090
ENTRYPOINT ["/usr/local/bin/jennah-proxy"]

FROM debian:bookworm-slim AS jennah
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates && rm -rf /var/lib/apt/lists/*
COPY --from=builder /out/jennah /usr/local/bin/jennah
EXPOSE 8080 8085
ENTRYPOINT ["/usr/local/bin/jennah"]
