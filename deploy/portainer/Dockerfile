FROM golang:1.26.11-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG REDLINE_COMMIT=""
RUN CGO_ENABLED=0 go build -trimpath \
    -ldflags "-X github.com/croutoncreations/redline/internal/version.Commit=${REDLINE_COMMIT}" \
    -o /redline ./cmd/redline

FROM node:22-bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl git openssh-client && rm -rf /var/lib/apt/lists/*
ARG CODEX_VERSION=0.166.0
ARG CLAUDE_CODE_VERSION=2.1.358
RUN npm install --global "@openai/codex@${CODEX_VERSION}" "@anthropic-ai/claude-code@${CLAUDE_CODE_VERSION}" \
    && npm cache clean --force && codex --version && claude --version
COPY --from=build /redline /usr/local/bin/redline
ENV HOME=/data
WORKDIR /data
CMD ["redline", "--config", "/data/redline.yaml", "serve", "--listen", "0.0.0.0:7436"]
