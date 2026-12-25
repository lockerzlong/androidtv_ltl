FROM golang:1.22-alpine AS builder

WORKDIR /src
COPY go.mod go.sum main.go ./
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w" -o /mstore-screen-relay .

FROM alpine:3.20
RUN apk add --no-cache ca-certificates tzdata
WORKDIR /app
COPY --from=builder /mstore-screen-relay /usr/local/bin/mstore-screen-relay

ENV PORT=8080
EXPOSE 8080

CMD ["mstore-screen-relay"]
