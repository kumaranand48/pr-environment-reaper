# Build stage
FROM golang:1.21-alpine AS builder

WORKDIR /app

RUN apk add --no-cache ca-certificates git openssh-client

COPY go.mod go.sum ./
RUN go mod download

COPY . .

RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -a -installsuffix cgo -ldflags="-w -s" -o /pr-environment-reaper .

# Runtime stage
FROM alpine:3.18

WORKDIR /

RUN apk --no-cache add ca-certificates git openssh-client

COPY --from=builder /pr-environment-reaper /pr-environment-reaper

RUN addgroup -S appgroup && adduser -S appuser -G appgroup
USER appuser

ENTRYPOINT ["/pr-environment-reaper"]
