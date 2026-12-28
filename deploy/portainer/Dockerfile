FROM golang:1.26.11-bookworm AS build
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -o /redline ./cmd/redline

FROM node:22-bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates git openssh-client && rm -rf /var/lib/apt/lists/*
RUN npm install --global @openai/codex@0.166.0
COPY --from=build /redline /usr/local/bin/redline
ENV HOME=/data
WORKDIR /data
CMD ["redline", "--config", "/data/redline.yaml", "serve", "--listen", "0.0.0.0:7436"]
