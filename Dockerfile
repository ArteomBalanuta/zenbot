# syntax=docker/dockerfile:1

ARG GO_VERSION=1.27.1

FROM golang:${GO_VERSION}-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
# The Pastor agent library is a private module. Pass a read-only token as the
# BuildKit secret `pastor_token`; it is used for this download only and is never
# written to an image layer.
ENV GOPRIVATE=github.com/ArteomBalanuta/pastor
RUN --mount=type=secret,id=pastor_token \
    token="$(cat /run/secrets/pastor_token 2>/dev/null || true)"; \
    if [ -n "$token" ]; then \
        export GIT_CONFIG_COUNT=1 \
            GIT_CONFIG_KEY_0="url.https://x-access-token:${token}@github.com/ArteomBalanuta/pastor.insteadOf" \
            GIT_CONFIG_VALUE_0="https://github.com/ArteomBalanuta/pastor"; \
    else \
        echo "No pastor_token build secret: the private Pastor module download will fail unless the repository is public." >&2; \
    fi; \
    go mod download
COPY VERSION version.go ./
COPY cmd ./cmd
COPY internal ./internal
COPY resources ./resources
# Both the embedded SQLite driver and SQL policy parser are pure Go.
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/zenbot ./cmd/zenbot

FROM debian:bookworm-slim
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates sqlite3 \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /app
COPY --from=build /out/zenbot /app/zenbot
COPY --from=build /src/resources /app/resources
COPY config.example.toml /app/config.toml
RUN mkdir -p /app/database
VOLUME ["/app/database"]
EXPOSE 6060
STOPSIGNAL SIGTERM
ENTRYPOINT ["/app/zenbot"]
