# Multi-stage production build for Fledge LMS Backend & Go Load Balancer
FROM golang:1.26-alpine AS builder

RUN apk add --no-cache git ca-certificates tzdata

WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w" -o /app/macroservice ./cmd/server/main.go
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w" -o /app/loadbalancer ./cmd/loadbalancer/main.go

FROM alpine:3.20
RUN apk --no-cache add ca-certificates tzdata wget \
    && addgroup -S appgroup \
    && adduser -S appuser -G appgroup

WORKDIR /app
COPY --from=builder /app/macroservice /app/macroservice
COPY --from=builder /app/loadbalancer /app/loadbalancer

USER appuser

ENV PORT=8081
EXPOSE 8080 8081

HEALTHCHECK --interval=30s --timeout=5s --start-period=15s --retries=3 \
  CMD wget -qO- "http://127.0.0.1:${PORT}/health" || exit 1

CMD ["/app/macroservice"]
