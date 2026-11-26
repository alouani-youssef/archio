# Build stage
FROM golang:1.25-alpine AS builder

WORKDIR /app

# Copy go mod and sum files
COPY go.mod go.sum ./

# Download all dependencies
RUN go mod download

# Copy the source code
COPY . .

# Build the API and worker binaries
# CGO_ENABLED=0 is used to ensure statically linked binaries
RUN CGO_ENABLED=0 GOOS=linux go build -o archio-api ./cmd/api \
 && CGO_ENABLED=0 GOOS=linux go build -o archio-worker ./cmd/worker

# Final stage
FROM alpine:3.22

# Set working directory for the final container
WORKDIR /app

# Copy the pre-built binaries from the previous stage
COPY --from=builder /app/archio-api /app/archio-worker ./

# Object storage volume mount point
RUN mkdir -p /data/objects && chmod 0750 /data/objects

# Expose the application port
EXPOSE 3000

# Run the API by default; the worker service overrides this with ./archio-worker
CMD ["./archio-api"]
