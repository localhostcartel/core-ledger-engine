# syntax=docker/dockerfile:1

FROM golang:1.25-alpine AS builder

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o /out/core-ledger ./cmd/server

FROM alpine:3.21

RUN adduser -D -H -u 10001 ledger
USER ledger

WORKDIR /app
COPY --from=builder /out/core-ledger /app/core-ledger

ENV APP_PORT=8080
EXPOSE 8080

ENTRYPOINT ["/app/core-ledger"]
