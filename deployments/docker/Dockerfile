# Build stage
# 1.25 required since go.mod's `go` directive was bumped by adding excelize
# (github.com/xuri/excelize/v2), which itself requires Go >= 1.25.
FROM golang:1.25-alpine AS builder

# Install build dependencies
RUN apk add --no-cache git

# Set working directory
WORKDIR /app

# Copy go mod files
COPY go.mod go.sum ./

# Download dependencies
RUN go mod download

# Copy source code
COPY cmd/ cmd/
COPY internal/ internal/
COPY configs/ configs/

# Build the application
RUN CGO_ENABLED=0 GOOS=linux go build -a -installsuffix cgo -o main ./cmd/api

# Runtime stage
FROM alpine:3.23

# HTTPS CA certificates and page extraction for the booking OCR pipeline.
RUN apk --no-cache add ca-certificates poppler-utils

# Create app directory
WORKDIR /root/

# Copy binary from builder
COPY --from=builder /app/main .

# Create uploads directory
RUN mkdir -p uploads

# Expose port
EXPOSE 8080

# Run the application
CMD ["./main"]
