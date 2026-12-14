FROM golang:1.27.5-alpine@sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1 AS builder

WORKDIR /app
COPY . .

RUN go build -o urusai

FROM alpine:3.25.0@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc

WORKDIR /app
COPY --from=builder /app/urusai /app/
COPY config.json /app/
RUN adduser -D -H urusai
USER urusai

ENTRYPOINT ["/app/urusai"]
