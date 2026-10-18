# Multi-stage Dockerfile for all Deferra services.
# Build with: docker build --build-arg SERVICE=<service-name> -t deferra-<service-name> .
# Each service lives under cmd/<service-name>/main.go.

FROM golang:latest AS builder

ARG SERVICE
RUN test -n "${SERVICE}" || (echo "SERVICE build arg is required" && exit 1)

WORKDIR /src
COPY go.mod go.sum* ./
RUN go mod download 2>/dev/null || true
COPY . .

RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
    go build -trimpath -ldflags="-s -w" -o /app ./cmd/${SERVICE}

RUN mkdir -p /bin_tools && \
    if [ "${SERVICE}" = "ops-api" ]; then \
      CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o /bin_tools/verifier ./cmd/verifier && \
      CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o /bin_tools/loadgen ./cmd/loadgen ; \
    fi

# --- Runtime ---
FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=builder /app /app
COPY --from=builder /src/web /web
COPY --from=builder /bin_tools /bin_tools

USER 65532:65532
ENTRYPOINT ["/app"]

